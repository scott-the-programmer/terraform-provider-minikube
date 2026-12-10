//go:generate go run github.com/golang/mock/mockgen -source=$GOFILE -destination=mock_$GOFILE -package=$GOPACKAGE
package lib

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"

	"github.com/spf13/viper"
	"k8s.io/klog/v2"
	cmdcfg "k8s.io/minikube/cmd/minikube/cmd/config"
	"k8s.io/minikube/pkg/libmachine/ssh"
	"k8s.io/minikube/pkg/minikube/config"
	"k8s.io/minikube/pkg/minikube/driver"
	"k8s.io/minikube/pkg/minikube/kubeconfig"
	"k8s.io/minikube/pkg/minikube/localpath"
	"k8s.io/minikube/pkg/minikube/node"
	"k8s.io/minikube/pkg/minikube/out/register"

	// Register drivers
	_ "k8s.io/minikube/pkg/minikube/registry/drvs"
)

const (
	Podman = "podman"
	Docker = "docker"

	MinExtraHANodes = 2
)

type ClusterClient interface {
	SetConfig(args MinikubeClientConfig)
	GetConfig() MinikubeClientConfig
	SetDependencies(dep MinikubeClientDeps)
	Start() (*kubeconfig.Settings, error)
	Delete() error
	GetClusterConfig() *config.ClusterConfig
	GetK8sVersion() string
	ApplyAddons(addons []string) error
	GetAddons() []string
}

type MinikubeClient struct {
	clusterConfig   *config.ClusterConfig
	clusterName     string
	addons          []string
	isoUrls         []string
	deleteOnFailure bool
	nodes           int
	ha              bool
	nativeSsh       bool

	// TfCreationLock is a mutex used to prevent multiple minikube clients from conflicting on Start().
	// Only set this if you're using MinikubeClient in a concurrent context
	TfCreationLock *sync.Mutex
	K8sVersion     string

	nRunner Cluster
	dLoader Downloader
}

type MinikubeClientConfig struct {
	ClusterConfig   *config.ClusterConfig
	ClusterName     string
	Addons          []string
	IsoUrls         []string
	DeleteOnFailure bool
	Nodes           int
	HA              bool
	NativeSsh       bool
}

type MinikubeClientDeps struct {
	Node       Cluster
	Downloader Downloader
}

// NewMinikubeClient creates a new MinikubeClient struct
func NewMinikubeClient(args MinikubeClientConfig, dep MinikubeClientDeps) *MinikubeClient {
	return &MinikubeClient{
		clusterConfig:   args.ClusterConfig,
		isoUrls:         args.IsoUrls,
		clusterName:     args.ClusterName,
		addons:          args.Addons,
		deleteOnFailure: args.DeleteOnFailure,
		TfCreationLock:  nil,
		nodes:           args.Nodes,
		nativeSsh:       args.NativeSsh,
		ha:              args.HA,

		nRunner: dep.Node,
		dLoader: dep.Downloader,
	}
}

func init() {
	registerLogging()
	klog.V(klog.Level(1))

	targetDir := localpath.MakeMiniPath("bin")
	new := fmt.Sprintf("%s:%s", targetDir, os.Getenv("PATH"))
	os.Setenv("PATH", new)

	register.Reg.SetStep(register.InitialSetup)

}

// SetConfig sets the clients configuration
func (e *MinikubeClient) SetConfig(args MinikubeClientConfig) {
	e.clusterConfig = args.ClusterConfig
	e.isoUrls = args.IsoUrls
	e.clusterName = args.ClusterName
	e.addons = args.Addons
	e.deleteOnFailure = args.DeleteOnFailure
	e.nodes = args.Nodes
	e.nativeSsh = args.NativeSsh
	e.ha = args.HA
}

// GetConfig retrieves the current clients configuration
func (e *MinikubeClient) GetConfig() MinikubeClientConfig {
	return MinikubeClientConfig{
		ClusterConfig:   e.clusterConfig,
		IsoUrls:         e.isoUrls,
		ClusterName:     e.clusterName,
		Addons:          e.addons,
		DeleteOnFailure: e.deleteOnFailure,
		Nodes:           e.nodes,
		HA:              e.ha,
		NativeSsh:       e.nativeSsh,
	}
}

// SetDependencies injects dependencies into the MinikubeClient
func (e *MinikubeClient) SetDependencies(dep MinikubeClientDeps) {
	e.nRunner = dep.Node
	e.dLoader = dep.Downloader
}

// Start starts the minikube creation process. If the cluster already exists, it will attempt to reuse it
func (e *MinikubeClient) Start() (*kubeconfig.Settings, error) {

	// By nature, viper references (here and within the internals of minikube) are not thread safe.
	// To keep our sanity, let's mutex this call and defer subsequent cluster starts
	if e.TfCreationLock != nil {
		e.TfCreationLock.Lock()
		defer e.TfCreationLock.Unlock()
	}

	viper.Set(cmdcfg.Bootstrapper, "kubeadm")
	viper.Set(config.ProfileName, e.clusterName)
	viper.Set("preload", true)
	viper.Set("ha", e.ha)

	url, err := e.downloadIsos()
	if err != nil {
		return nil, err
	}

	e.clusterConfig.MinikubeISO = url
	if e.clusterConfig.Driver == Podman || e.clusterConfig.Driver == Docker { // use volume mounts for container runtimes
		e.clusterConfig.ContainerVolumeMounts = []string{e.clusterConfig.MountString}
	}

	if e.nativeSsh {
		ssh.SetDefaultClient(ssh.Native)
	} else {
		ssh.SetDefaultClient(ssh.External)
	}

	mRunner, preExists, mAPI, host, err := e.nRunner.Provision(e.clusterConfig, &e.clusterConfig.Nodes[0], true)
	if err != nil {
		return nil, err
	}
	primary := &e.clusterConfig.Nodes[0]
	if err := restoreExistingControlPlaneIP(primary, preExists, func() (string, error) {
		return host.Driver.GetIP()
	}, e.clusterConfig.Driver, e.clusterName); err != nil {
		return nil, err
	}
	starter := node.Starter{
		Runner:         mRunner,
		PreExists:      preExists,
		StopK8s:        false,
		MachineAPI:     mAPI,
		Host:           host,
		Cfg:            e.clusterConfig,
		Node:           primary,
		ExistingAddons: e.clusterConfig.Addons,
	}

	kc, err := e.nRunner.Start(starter)
	if err != nil {
		return nil, err
	}

	e.clusterConfig, err = e.addHANodes(e.clusterConfig)
	if err != nil {
		return nil, err
	}

	err = e.provisionNodes(starter)
	if err != nil {
		return nil, err
	}

	klog.Flush()

	if err := e.setAddons(e.addons, true); err != nil {
		return nil, fmt.Errorf("apply addons: %w", err)
	}

	return kc, nil
}

func restoreExistingControlPlaneIP(primary *config.Node, preExists bool, getIP func() (string, error), driverName, clusterName string) error {
	if !preExists || primary.IP != "" {
		return nil
	}
	ip, err := getIP()
	if err != nil {
		return fmt.Errorf("get IP for existing control-plane node in %q: %w", clusterName, err)
	}
	if ip == "" {
		return fmt.Errorf("existing control-plane node in %q has no IP address", clusterName)
	}
	if ip == "127.0.0.1" && driver.IsQEMU(driverName) {
		ip = "10.0.2.15"
	}
	primary.IP = ip
	return nil
}

func (e *MinikubeClient) addHANodes(cc *config.ClusterConfig) (*config.ClusterConfig, error) {
	if e.ha && e.nodes-1 < MinExtraHANodes { // excluding the initial node
		return nil, errors.New("you need at least 3 nodes for high availability")
	}

	var err error
	if e.ha {
		for i := 0; i < MinExtraHANodes; i++ {
			cc, err = e.nRunner.AddControlPlaneNode(cc,
				cc.KubernetesConfig.KubernetesVersion,
				cc.APIServerPort,
				cc.KubernetesConfig.ContainerRuntime)
			if err != nil {
				return nil, err
			}
		}

		e.nodes -= MinExtraHANodes
	}

	return cc, nil

}

func (e *MinikubeClient) provisionNodes(starter node.Starter) error {
	// Remaining nodes
	for i := 0; i < e.nodes-1; i++ { // excluding the initial node
		err := e.nRunner.AddWorkerNode(e.clusterConfig,
			starter.Cfg.KubernetesConfig.KubernetesVersion,
			starter.Cfg.APIServerPort,
			starter.Cfg.KubernetesConfig.ContainerRuntime)
		if err != nil {
			return err
		}
	}

	return nil
}

func (e *MinikubeClient) ApplyAddons(addons []string) error {

	// By nature, viper references (here and within the internals of minikube) are not thread safe.
	// To keep our sanity, let's mutex this call and defer subsequent cluster starts
	if e.TfCreationLock != nil {
		e.TfCreationLock.Lock()
		defer e.TfCreationLock.Unlock()
	}

	viper.Set(config.ProfileName, e.clusterName)

	addonsToDelete := diff(e.addons, addons)
	err := e.setAddons(addonsToDelete, false)
	if err != nil {
		return err
	}

	addonsToAdd := diff(addons, e.addons)
	err = e.setAddons(addonsToAdd, true)
	if err != nil {
		return err
	}

	e.addons = addons

	return nil
}

func (e *MinikubeClient) GetAddons() []string {
	addons := make([]string, 0)
	for addon, enabled := range e.GetClusterConfig().Addons {
		if enabled {
			addons = append(addons, addon)
		}
	}

	return addons
}

func diff(addonsA, addonsB []string) []string {
	lookupB := make(map[string]struct{}, len(addonsB))
	for _, addon := range addonsB {
		lookupB[addon] = struct{}{}
	}
	var diff []string
	for _, addon := range addonsA {
		if _, found := lookupB[addon]; !found {
			diff = append(diff, addon)
		}
	}
	return diff
}

// DiffAddons returns addons in before that are missing from after.
func DiffAddons(before, after []string) []string {
	return diff(before, after)
}

func (e *MinikubeClient) setAddons(addons []string, val bool) error {
	for _, addon := range addons {
		err := e.nRunner.SetAddon(e.clusterName, addon, strconv.FormatBool(val))
		if err != nil {
			return err
		}
	}

	return nil
}

// Delete deletes the given cluster associated with the cluster config
func (e *MinikubeClient) Delete() error {
	_, err := e.nRunner.Delete(e.clusterConfig, e.clusterName)
	if err != nil {
		return err
	}
	return nil
}

// GetClusterConfig retrieves the latest cluster config from minikube
func (e *MinikubeClient) GetClusterConfig() *config.ClusterConfig {
	return e.nRunner.Get(e.clusterName)
}

func (e *MinikubeClient) GetK8sVersion() string {
	return e.K8sVersion
}

// downloadIsos retrieve all prerequisite images prior to provisioning
func (e *MinikubeClient) downloadIsos() (string, error) {
	url, err := e.dLoader.ISO(e.isoUrls, true)
	if err != nil {
		return "", err
	}

	err = e.dLoader.PreloadTarball(e.clusterConfig.KubernetesConfig.KubernetesVersion,
		e.clusterConfig.KubernetesConfig.ContainerRuntime,
		e.clusterConfig.Driver)
	if err != nil {
		return "", err
	}

	return url, nil
}
