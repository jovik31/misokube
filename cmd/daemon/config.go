package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	defaultSocketPath = "/var/run/misokube/misokube.sock"
	defaultStateDir   = "/var/lib/cni/tenantcni/ipam"
	defaultMTU        = 1450
)

type config struct {
	checkReady bool
	kubeconfig string
	nodeName   string
	namespace  string

	socketPath string
	stateDir   string
	mtu        int

	// Optional for now. When set, the daemon installs Pod egress
	// masquerading for traffic leaving the cluster-wide Pod CIDR.
	clusterPodCIDR string
	serviceCIDR    string
	kubeProxyMode  string

	resyncPeriod time.Duration
}

func parseConfig() config {
	var cfg config
	cfg.namespace = os.Getenv("POD_NAMESPACE")
	if cfg.namespace == "" {
		cfg.namespace = "default"
	}

	flag.StringVar(
		&cfg.kubeconfig,
		"kubeconfig",
		"",
		"path to kubeconfig file; when empty, in-cluster config is tried first and the default kubeconfig is used as a fallback",
	)
	flag.StringVar(
		&cfg.nodeName,
		"node-name",
		os.Getenv("NODE_NAME"),
		"Kubernetes Node name; defaults to NODE_NAME",
	)
	flag.StringVar(
		&cfg.socketPath,
		"socket-path",
		defaultSocketPath,
		"Unix domain socket used by the MIsoKube CNI shim",
	)
	flag.StringVar(
		&cfg.stateDir,
		"state-dir",
		defaultStateDir,
		"node-local durable IPAM state directory",
	)
	flag.IntVar(
		&cfg.mtu,
		"mtu",
		defaultMTU,
		"Pod veth and VXLAN MTU",
	)
	flag.StringVar(
		&cfg.clusterPodCIDR,
		"cluster-pod-cidr",
		os.Getenv("CLUSTER_POD_CIDR"),
		"optional cluster-wide IPv4 Pod CIDR used for egress masquerading",
	)
	flag.StringVar(
		&cfg.serviceCIDR,
		"service-cidr",
		os.Getenv("SERVICE_CIDR"),
		"IPv4 Service CIDR override (default comes from the cluster's ServiceCIDR)",
	)
	flag.DurationVar(
		&cfg.resyncPeriod,
		"resync-period",
		0,
		"shared informer resync period; 0 disables periodic resync",
	)

	flag.StringVar(&cfg.kubeProxyMode, "kube-proxy-mode", os.Getenv("MISOKUBE_KUBE_PROXY_MODE"),
		"set none on a cluster without kube-proxy to enable tenant-aware eBPF Service selection")
	flag.BoolVar(&cfg.checkReady, "check-ready", false, "check local CNI admission readiness and exit")
	flag.Parse()
	return cfg
}

func buildRESTConfig(cfg config) (*rest.Config, error) {
	if cfg.kubeconfig != "" {
		restConfig, err := clientcmd.BuildConfigFromFlags("", cfg.kubeconfig)
		if err != nil {
			return nil, fmt.Errorf("build kubeconfig %q: %w", cfg.kubeconfig, err)
		}
		return restConfig, nil
	}

	if restConfig, err := rest.InClusterConfig(); err == nil {
		return restConfig, nil
	}

	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	clientConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		loadingRules,
		&clientcmd.ConfigOverrides{},
	)

	restConfig, err := clientConfig.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("build default kubeconfig: %w", err)
	}
	return restConfig, nil
}
