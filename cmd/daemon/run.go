package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"github/misokube/internal/cniserver"
	"github/misokube/internal/ebpfmanager"
	"github/misokube/internal/nodeipam"
	"github/misokube/internal/noderouting"
	"github/misokube/internal/nodewatcher"
	"github/misokube/internal/podnetwork"
	"github/misokube/internal/podwatcher"
	"github/misokube/internal/policyhealth"
	"github/misokube/internal/servicemetrics"
	"github/misokube/internal/servicepolicy"
	"github/misokube/pkg/ebpf/loader"
	tenantclient "github/misokube/pkg/generated/clientset/versioned"
	tenantinformers "github/misokube/pkg/generated/informers/externalversions"
	"github/misokube/pkg/ipam/bitmap"
	"github/misokube/pkg/network"
	filestore "github/misokube/pkg/store/file"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

func run(ctx context.Context, cfg config, logger klog.Logger) error {
	if err := cfg.configureServiceProxy(); err != nil {
		return err
	}
	metricsPort, err := cfg.metricsPort()
	if err != nil {
		return err
	}
	if cfg.nodeName == "" {
		return fmt.Errorf("node name is empty; set --node-name or NODE_NAME")
	}
	if cfg.stateDir == "" {
		return fmt.Errorf("state directory is empty")
	}
	if cfg.socketPath == "" {
		return fmt.Errorf("socket path is empty")
	}
	if cfg.mtu <= 0 {
		return fmt.Errorf("invalid MTU %d", cfg.mtu)
	}

	restConfig, err := buildRESTConfig(cfg)
	if err != nil {
		return err
	}
	logAPIUsage(ctx, restConfig, cfg.nodeName, logger)

	kubeClient, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("create kubernetes client: %w", err)
	}

	node, err := kubeClient.CoreV1().Nodes().Get(
		ctx,
		cfg.nodeName,
		metav1.GetOptions{},
	)
	if err != nil {
		return fmt.Errorf("get local Node %s: %w", cfg.nodeName, err)
	}

	nodePodCIDR, err := nodeIPv4PodCIDR(node)
	if err != nil {
		return err
	}
	vtep, err := noderouting.VTEPAddress(nodePodCIDR)
	if err != nil {
		return fmt.Errorf("derive local VTEP address: %w", err)
	}
	serviceCIDR, err := resolveServiceCIDR(ctx, kubeClient.NetworkingV1().ServiceCIDRs(),
		cfg.serviceCIDR, cfg.clusterPodCIDR, nodePodCIDR)
	if err != nil {
		return err
	}

	allocator, err := bitmap.New(
		nodePodCIDR,
		bitmap.WithReserved(
			reservedNodeAddresses(nodePodCIDR)...,
		),
	)
	if err != nil {
		return fmt.Errorf("create node IP allocator for %s: %w", nodePodCIDR, err)
	}

	stateStore, err := filestore.Open(cfg.stateDir)
	if err != nil {
		return fmt.Errorf("open node IPAM state %q: %w", cfg.stateDir, err)
	}
	defer func() {
		if err := stateStore.Close(); err != nil {
			logger.Error(err, "close node IPAM state")
		}
	}()

	ipam, err := nodeipam.New(allocator, stateStore)
	if err != nil {
		return fmt.Errorf("create node IPAM: %w", err)
	}
	if err := ipam.Restore(ctx); err != nil {
		return fmt.Errorf("restore node IPAM: %w", err)
	}

	networkOps := network.NewLinux()
	if err := networkOps.EnableIPv4Forwarding(); err != nil {
		return err
	}

	var clusterPodCIDR netip.Prefix
	if cfg.clusterPodCIDR != "" {
		clusterPodCIDR, err = netip.ParsePrefix(cfg.clusterPodCIDR)
		if err != nil {
			return fmt.Errorf(
				"parse cluster Pod CIDR %q: %w",
				cfg.clusterPodCIDR,
				err,
			)
		}
		clusterPodCIDR = clusterPodCIDR.Masked()
		if !clusterPodCIDR.Addr().Is4() {
			return fmt.Errorf(
				"cluster Pod CIDR must be IPv4, got %s",
				clusterPodCIDR,
			)
		}
		if clusterPodCIDR.Bits() > nodePodCIDR.Bits() || !clusterPodCIDR.Contains(nodePodCIDR.Addr()) {
			return fmt.Errorf("node Pod CIDR %s is outside cluster Pod CIDR %s", nodePodCIDR, clusterPodCIDR)
		}
	}
	routingConfig := noderouting.DefaultConfig(cfg.mtu)
	var serviceGuard *servicepolicy.Guard
	var nodeIP netip.Addr
	if cfg.kubeProxyMode == "none" {
		nodeIP, err = nodewatcher.NodeInternalIPv4(node)
		if err != nil {
			return err
		}
		loader.EnableNativeServices()
		serviceGuard, err = servicepolicy.NewBPFGuard(serviceCIDR, clusterPodCIDR, nodeIP, vtep.Addr(), stateStore)
	} else {
		if clusterPodCIDR.IsValid() {
			if err := networkOps.EnsureIPv4Masquerade(clusterPodCIDR); err != nil {
				return err
			}
		}
		if err := loader.ReplaceServiceSelectors(nil, nil); err != nil {
			return fmt.Errorf("disable eBPF Service selection: %w", err)
		}
		serviceGuard, err = servicepolicy.NewGuard(serviceCIDR, servicePodInterfaceGroup, routingConfig.InterfaceName, stateStore)
	}
	if err != nil {
		return fmt.Errorf("create Service guard: %w", err)
	}
	// POSTROUTING runs before TC egress. Remove only our old managed
	// rule when upgrading an existing native selector snapshot.
	if cfg.kubeProxyMode == "none" && clusterPodCIDR.IsValid() {
		upgrade, err := loader.PrepareMasqueradeMigration()
		if err != nil {
			return fmt.Errorf("inspect previous native egress configuration: %w", err)
		}
		if upgrade {
			if err := networkOps.RemoveIPv4Masquerade(clusterPodCIDR); err != nil {
				return err
			}
		}
	}
	// Fence surviving hooks before restoring any interface or accepting ADDs.
	if _, err := serviceGuard.Replace(ctx, servicepolicy.Policy{}, 0); err != nil {
		return fmt.Errorf("install deny-only Service guard: %w", err)
	}
	if cfg.kubeProxyMode == "none" {
		if err := loader.EnsureServiceHooks(serviceCIDR, nodeIP); err != nil {
			return fmt.Errorf("attach eBPF Service hooks: %w", err)
		}
		logger.Info("attached tenant-aware eBPF Service routing", "serviceCIDR", serviceCIDR)
	}
	if err := loader.ReplaceDNSBackends(nil); err != nil {
		return fmt.Errorf("clear DNS backend identities: %w", err)
	}
	if err := loader.ReplaceDirectIdentities(nil, 0); err != nil {
		return fmt.Errorf("clear direct Pod identities: %w", err)
	}
	networkOps.SetPodInterfaceGroup(servicePodInterfaceGroup)
	datapath := ebpfmanager.NewWithServiceReplies()

	podNetwork, err := podnetwork.New(
		ipam,
		networkOps,
		datapath,
		cfg.mtu,
	)
	if err != nil {
		return fmt.Errorf("create Pod network configurator: %w", err)
	}

	if err := reconcileAllocationTenants(ctx, kubeClient, cfg.nodeName, ipam, podNetwork); err != nil {
		return fmt.Errorf("restore Pod tenant identities: %w", err)
	}
	recovery, err := podNetwork.Recover(ctx)
	if err != nil {
		return fmt.Errorf("recover local Pod networking: %w", err)
	}

	logger.Info(
		"restored local state",
		"node", cfg.nodeName,
		"podCIDR", nodePodCIDR.String(),
		"allocations", len(ipam.List()),
		"recoveredDatapaths", recovery.Recovered,
		"pendingLocalEndpoints", recovery.Pending,
		"missingVeth", recovery.MissingVeth,
	)

	routingConfig.ServiceReplies = true
	nodeRouting, err := noderouting.New(networkOps, routingConfig)
	if err != nil {
		return fmt.Errorf("create node routing: %w", err)
	}

	coreFactory := informers.NewSharedInformerFactory(
		kubeClient,
		cfg.resyncPeriod,
	)
	podInformer := coreFactory.Core().V1().Pods()
	nodeInformer := coreFactory.Core().V1().Nodes()
	namespaceInformer := coreFactory.Core().V1().Namespaces()
	var trackAddresses bool
	if _, err := kubeClient.NetworkingV1().IPAddresses().List(ctx, metav1.ListOptions{Limit: 1}); err == nil {
		trackAddresses = true
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("discover Service IP allocation API: %w", err)
	} else {
		logger.Info("Service IPAddress API unavailable, tracking allocations by Service UID")
	}

	remotePodWatcher, err := podwatcher.New(
		logger,
		cfg.nodeName,
		podInformer.Informer(),
		podInformer.Lister(),
		nodeInformer.Informer(),
		nodeInformer.Lister(),
		datapath,
	)
	if err != nil {
		return fmt.Errorf("create Pod watcher: %w", err)
	}
	remotePodWatcher.SetNamespaceInformer(namespaceInformer.Informer(), namespaceInformer.Lister())

	routingWatcher, err := nodewatcher.New(
		logger,
		cfg.nodeName,
		node.UID,
		nodePodCIDR,
		nodeInformer.Informer(),
		nodeInformer.Lister(),
		kubeClient.CoreV1().Nodes(),
		nodeRouting,
	)
	if err != nil {
		return fmt.Errorf("create Node watcher: %w", err)
	}

	tenantAPIClient, err := tenantclient.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("create Service policy Tenant client: %w", err)
	}
	tenantFactory := tenantinformers.NewSharedInformerFactory(tenantAPIClient, cfg.resyncPeriod)
	policyInformers := []cache.SharedIndexInformer{
		tenantFactory.MIsoKube().V1().Tenants().Informer(), namespaceInformer.Informer(), podInformer.Informer(),
		coreFactory.Core().V1().Services().Informer(), coreFactory.Discovery().V1().EndpointSlices().Informer(),
	}
	if trackAddresses {
		policyInformers = append(policyInformers, coreFactory.Networking().V1().IPAddresses().Informer())
	}
	publisher := policyhealth.NewPublisher(kubeClient.CoordinationV1().Leases(cfg.namespace), node)
	serviceWatcher, err := servicepolicy.NewWatcher(
		logger, serviceCIDR,
		servicepolicy.SnapshotReader{
			Kubernetes: kubeClient, Tenants: tenantAPIClient, NodeName: cfg.nodeName, NodeUID: node.UID, TrackAddresses: trackAddresses,
			ReconcileAttachments: func(ctx context.Context, began time.Time, pods []*corev1.Pod, namespaces []*corev1.Namespace) error {
				if err := revokeInvalidBindings(ctx, ipam.List(), podNetwork.Revoke, pods, namespaces); err != nil {
					return err
				}
				live := make(map[string]bool, len(pods))
				for _, pod := range pods {
					if pod.DeletionTimestamp == nil {
						live[string(pod.UID)] = true
					}
				}
				return ipam.ReapRetired(ctx, began, live, servicepolicy.PodIPReuseDelay)
			},
		},
		policyInformers, datapath.LocalServicePods, serviceGuard, loader.ReplaceDNSBackends, loader.ReplaceDirectIdentities, publisher,
		routingWatcher.Epoch, remotePodWatcher.Epoch,
	)
	if err != nil {
		return fmt.Errorf("create Service policy watcher: %w", err)
	}

	// Keep CNI bursts from consuming the policy refresh client's rate budget.
	attachmentCore, err := coreclient.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("create CNI API client: %w", err)
	}
	attachmentTenants, err := tenantclient.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("create CNI tenant client: %w", err)
	}
	var live func() bool
	if cfg.kubeProxyMode == "none" {
		live = func() bool {
			// The Service loop starts only after both local datapaths are ready.
			const limit = servicepolicy.ProgressTimeout
			return routingWatcher.LocalWorkLive(limit) && remotePodWatcher.LocalWorkLive(limit) && serviceWatcher.Live()
		}
	}
	cniServer, err := cniserver.New(cfg.socketPath, cfg.nodeName, cniserver.Authority{
		Core: attachmentCore, Tenants: attachmentTenants.MIsoKubeV1().Tenants(), NodeUID: node.UID,
		Live: live,
		AttachmentEpoch: func() uint64 {
			if err := loader.CheckDirectIdentities(); err != nil {
				logger.Error(err, "CNI readiness check failed for direct Pod policy")
				return 0
			}
			return serviceWatcher.AttachmentEpoch()
		},
	}, podNetwork, "")
	if err != nil {
		return fmt.Errorf("create CNI server: %w", err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if cfg.kubeProxyMode == "none" {
		var metrics *servicemetrics.Exporter
		if metricsPort != 0 {
			metrics = servicemetrics.New(cfg.nodeName, serviceWatcher.Stats, live)
			go metrics.Run(runCtx, metricsPort, logger)
		}
		go collectServiceFlows(runCtx, logger, metrics)
	}

	// The watchers registered their handlers before the shared informer factory starts.
	coreFactory.Start(runCtx.Done())
	tenantFactory.Start(runCtx.Done())

	podWatcherErr := make(chan error, 1)
	go func() {
		podWatcherErr <- remotePodWatcher.Run(runCtx)
	}()

	nodeWatcherErr := make(chan error, 1)
	go func() {
		nodeWatcherErr <- routingWatcher.Run(runCtx)
	}()
	serviceWatcherErr := make(chan error, 1)
	// Never advertise a heartbeat before routing and identities are ready.
	go func() {
		// Invalidate the previous process's heartbeat even when a broken
		// tunnel or a full endpoint map keeps startup pending indefinitely.
		prepareCtx, stop := context.WithTimeout(runCtx, 5*time.Second)
		if err := publisher.Prepare(prepareCtx); err != nil {
			logger.Error(err, "could not clear previous policy heartbeat, will retry before publication")
		}
		stop()
		for _, ready := range []<-chan struct{}{remotePodWatcher.Ready(), routingWatcher.Ready()} {
			select {
			case <-runCtx.Done():
				return
			case <-ready:
			}
		}
		serviceWatcherErr <- serviceWatcher.Run(runCtx)
	}()

	// DEL must remain available during startup and repair. ADD and STATUS
	// require a published policy matching both live datapath epochs.
	cniErr := make(chan error, 1)
	go func() {
		cniErr <- cniServer.Run(runCtx)
	}()

	podReady := remotePodWatcher.Ready()
	nodeReady := routingWatcher.Ready()
	serviceReady := serviceWatcher.Ready()
	for podReady != nil || nodeReady != nil || serviceReady != nil {
		select {
		case <-podReady:
			podReady = nil
			logger.Info("remote Pod state reconciled")
		case <-nodeReady:
			nodeReady = nil
			logger.Info("node routing reconciled")
		case <-serviceReady:
			serviceReady = nil
			logger.Info("Service policy reconciled", "serviceCIDR", serviceCIDR.String())

		case err := <-podWatcherErr:
			if err == nil && runCtx.Err() != nil {
				return nil
			}
			return fmt.Errorf("pod watcher stopped before readiness: %w", err)

		case err := <-nodeWatcherErr:
			if err == nil && runCtx.Err() != nil {
				return nil
			}
			return fmt.Errorf("node watcher stopped before readiness: %w", err)
		case err := <-serviceWatcherErr:
			if runCtx.Err() != nil {
				return nil
			}
			return fmt.Errorf("service policy watcher stopped before readiness: %w", err)
		case err := <-cniErr:
			if runCtx.Err() != nil {
				return nil
			}
			return fmt.Errorf("CNI server stopped before readiness: %w", err)

		case <-runCtx.Done():
			return nil
		}
	}

	logger.Info(
		"daemon started",
		"node", cfg.nodeName,
		"podCIDR", nodePodCIDR.String(),
		"vtepIP", vtep.String(),
		"socket", cfg.socketPath,
	)
	defer logger.Info("daemon stopped", "node", cfg.nodeName)

	select {
	case <-runCtx.Done():
		return nil

	case err := <-podWatcherErr:
		cancel()
		if err == nil || errors.Is(err, context.Canceled) {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("pod watcher stopped unexpectedly")
		}
		return fmt.Errorf("pod watcher stopped: %w", err)

	case err := <-nodeWatcherErr:
		cancel()
		if err == nil || errors.Is(err, context.Canceled) {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("node watcher stopped unexpectedly")
		}
		return fmt.Errorf("node watcher stopped: %w", err)
	case err := <-serviceWatcherErr:
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("service policy watcher stopped: %w", err)

	case err := <-cniErr:
		cancel()
		if err == nil || errors.Is(err, context.Canceled) {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("CNI server stopped unexpectedly")
		}
		return fmt.Errorf("CNI server stopped: %w", err)
	}
}

func nodeIPv4PodCIDR(node *corev1.Node) (netip.Prefix, error) {
	if node == nil {
		return netip.Prefix{}, fmt.Errorf("local Node is nil")
	}

	candidates := make([]string, 0, len(node.Spec.PodCIDRs)+1)
	candidates = append(candidates, node.Spec.PodCIDRs...)
	if node.Spec.PodCIDR != "" {
		candidates = append(candidates, node.Spec.PodCIDR)
	}

	for _, value := range candidates {
		if value == "" {
			continue
		}

		prefix, err := netip.ParsePrefix(value)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf(
				"parse PodCIDR %q for Node %s: %w",
				value,
				node.Name,
				err,
			)
		}
		prefix = prefix.Masked()
		if prefix.Addr().Is4() {
			return prefix, nil
		}
	}

	return netip.Prefix{}, fmt.Errorf(
		"node %s does not have an IPv4 PodCIDR",
		node.Name,
	)
}

func reservedNodeAddresses(prefix netip.Prefix) []netip.Addr {
	prefix = prefix.Masked()
	if !prefix.IsValid() || !prefix.Addr().Is4() {
		return nil
	}

	reserved := make(map[netip.Addr]struct{}, 4)
	reserved[prefix.Addr()] = struct{}{}
	reserved[ipv4LastAddr(prefix)] = struct{}{}

	if vtep, err := noderouting.VTEPAddress(prefix); err == nil {
		reserved[vtep.Addr()] = struct{}{}
	}

	out := make([]netip.Addr, 0, len(reserved))
	for addr := range reserved {
		out = append(out, addr)
	}
	return out
}

func ipv4LastAddr(prefix netip.Prefix) netip.Addr {
	prefix = prefix.Masked()
	baseBytes := prefix.Addr().As4()
	base := uint64(binary.BigEndian.Uint32(baseBytes[:]))
	hostBits := uint(32 - prefix.Bits())
	last := base | ((uint64(1) << hostBits) - 1)

	var out [4]byte
	binary.BigEndian.PutUint32(out[:], uint32(last))
	return netip.AddrFrom4(out)
}

// The datapath enforces timeouts even while the agent is down. Periodic
// collection recovers idle capacity independently of policy changes.
func collectServiceFlows(ctx context.Context, logger klog.Logger, metrics *servicemetrics.Exporter) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			err := loader.CollectNativeServices()
			if metrics != nil {
				metrics.RecordGC(err)
			}
			if err != nil {
				logger.Error(err, "Service flow collection failed")
			}
		}
	}
}
