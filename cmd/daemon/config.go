package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"github/misokube/pkg/ebpf/loader"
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
	checkLive  bool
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

	serviceTenantFlowLimit        string
	serviceTenantReservationLimit string
	serviceMetricsPort            string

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
		"set none on a cluster without kube-proxy to enable tenant-aware eBPF Service routing")
	flag.StringVar(&cfg.serviceTenantFlowLimit, "service-tenant-flow-limit", os.Getenv("MISOKUBE_SERVICE_TENANT_FLOW_LIMIT"),
		"ordinary eBPF flow limit per tenant on this node (1-65535, default 8192, plus 256 for verified DNS/API)")
	flag.StringVar(&cfg.serviceTenantReservationLimit, "service-tenant-reservation-limit", os.Getenv("MISOKUBE_SERVICE_TENANT_RESERVATION_LIMIT"),
		"ordinary eBPF reservation limit per tenant on this node (flow limit to 131071, default 16384, plus 512 for verified DNS/API)")
	flag.StringVar(&cfg.serviceMetricsPort, "service-metrics-port", os.Getenv("MISOKUBE_SERVICE_METRICS_PORT"),
		"native eBPF Prometheus port on 127.0.0.1 (1024-65535, default 0 disables)")
	flag.BoolVar(&cfg.checkReady, "check-ready", false, "check local CNI admission readiness and exit")
	flag.BoolVar(&cfg.checkLive, "check-live", false, "check local native policy loop progress and exit")
	flag.Parse()
	return cfg
}

func (cfg config) metricsPort() (uint16, error) {
	raw := cfg.serviceMetricsPort
	if cfg.kubeProxyMode != "none" || raw == "" || raw == "0" {
		return 0, nil
	}
	port, err := strconv.ParseUint(raw, 10, 16)
	if err != nil || port < 1024 || strconv.FormatUint(port, 10) != raw {
		return 0, fmt.Errorf("invalid --service-metrics-port %q: expected 0 or 1024-65535", raw)
	}
	return uint16(port), nil
}

// Only the proxy-free datapath uses tenant Service limits.
func (cfg config) configureServiceProxy() error {
	switch cfg.kubeProxyMode {
	case "", "auto", "iptables", "nftables":
		return nil
	case "none":
	default:
		return fmt.Errorf("unsupported kube-proxy mode %q", cfg.kubeProxyMode)
	}
	parse := func(raw string, fallback uint32) (uint32, error) {
		if raw == "" {
			return fallback, nil
		}
		n, err := strconv.ParseUint(raw, 10, 32)
		return uint32(n), err
	}
	flows, err := parse(cfg.serviceTenantFlowLimit, loader.DefaultServiceTenantFlowLimit)
	if err != nil {
		return fmt.Errorf("invalid --service-tenant-flow-limit: %w", err)
	}
	reservations, err := parse(cfg.serviceTenantReservationLimit, loader.DefaultServiceTenantReservationLimit)
	if err != nil {
		return fmt.Errorf("invalid --service-tenant-reservation-limit: %w", err)
	}
	return loader.SetServiceTenantLimits(flows, reservations)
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
