package servicepolicy

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"reflect"
	"time"

	tenantinformers "github/misokube/pkg/generated/informers/externalversions/misokube.com/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/labels"
	coreinformers "k8s.io/client-go/informers/core/v1"
	discoveryinformers "k8s.io/client-go/informers/discovery/v1"
	networkinginformers "k8s.io/client-go/informers/networking/v1"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
)

// Watcher reconciles node-local Service authorization from informer snapshots.
type Watcher struct {
	logger      klog.Logger
	serviceCIDR netip.Prefix
	tenants     tenantinformers.TenantInformer
	namespaces  coreinformers.NamespaceInformer
	services    coreinformers.ServiceInformer
	pods        coreinformers.PodInformer
	slices      discoveryinformers.EndpointSliceInformer
	addresses   networkinginformers.IPAddressInformer
	localPods   func() []LocalPod
	replace     func(context.Context, []TenantPolicy) error
	replaceDNS  func([]netip.Addr) error
	queue       workqueue.TypedRateLimitingInterface[struct{}]
	ready       chan struct{}
	installed   bool
	last        []TenantPolicy
	lastDNS     []netip.Addr
}

// NewWatcher registers for every input before the shared informer factory starts.
func NewWatcher(logger klog.Logger, serviceCIDR netip.Prefix,
	tenants tenantinformers.TenantInformer,
	namespaces coreinformers.NamespaceInformer, services coreinformers.ServiceInformer,
	pods coreinformers.PodInformer, slices discoveryinformers.EndpointSliceInformer,
	addresses networkinginformers.IPAddressInformer,
	localPods func() []LocalPod, replace func(context.Context, []TenantPolicy) error,
	replaceDNS func([]netip.Addr) error,
) (*Watcher, error) {
	w := &Watcher{
		logger: logger.WithName("service-policy"), serviceCIDR: serviceCIDR,
		tenants: tenants, namespaces: namespaces, services: services, pods: pods, slices: slices, addresses: addresses,
		localPods: localPods, replace: replace, replaceDNS: replaceDNS, ready: make(chan struct{}),
		queue: workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[struct{}]()),
	}
	handlers := cache.ResourceEventHandlerFuncs{
		AddFunc:    func(_ any) { w.queue.Add(struct{}{}) },
		UpdateFunc: func(_, _ any) { w.queue.Add(struct{}{}) },
		DeleteFunc: func(_ any) { w.queue.Add(struct{}{}) },
	}
	informers := []cache.SharedIndexInformer{
		tenants.Informer(), namespaces.Informer(), services.Informer(), pods.Informer(), slices.Informer(),
	}
	if addresses != nil {
		informers = append(informers, addresses.Informer())
	}
	for _, informer := range informers {
		if _, err := informer.AddEventHandler(handlers); err != nil {
			w.queue.ShutDown()
			return nil, fmt.Errorf("register Service policy handler: %w", err)
		}
	}
	return w, nil
}

// Ready closes after the first complete policy installation.
func (w *Watcher) Ready() <-chan struct{} { return w.ready }

// Run serializes replacements. A periodic reconcile also observes local CNI
// changes that can complete independently of an informer notification.
func (w *Watcher) Run(ctx context.Context) error {
	defer w.queue.ShutDown()
	synced := []cache.InformerSynced{w.tenants.Informer().HasSynced, w.namespaces.Informer().HasSynced,
		w.services.Informer().HasSynced, w.pods.Informer().HasSynced, w.slices.Informer().HasSynced}
	if w.addresses != nil {
		synced = append(synced, w.addresses.Informer().HasSynced)
	}
	if !cache.WaitForCacheSync(ctx.Done(), synced...) {
		return fmt.Errorf("sync Service policy informer caches: %w", ctx.Err())
	}
	if err := w.reconcile(ctx); err != nil {
		return fmt.Errorf("install initial Service policy: %w", err)
	}
	close(w.ready)
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				w.queue.ShutDown()
				return
			case <-ticker.C:
				w.queue.Add(struct{}{})
			}
		}
	}()
	for {
		key, stopped := w.queue.Get()
		if stopped || ctx.Err() != nil {
			return nil
		}
		if err := w.reconcile(ctx); err != nil && ctx.Err() == nil {
			w.logger.Error(err, "reconcile Service policy")
			w.queue.AddRateLimited(key)
		} else {
			w.queue.Forget(key)
		}
		w.queue.Done(key)
	}
}

func (w *Watcher) reconcile(ctx context.Context) error {
	if err := w.apply(ctx); err != nil {
		if ctx.Err() != nil {
			return err
		}
		if closeErr := errors.Join(w.replace(ctx, nil), w.replaceDNS(nil)); closeErr != nil {
			w.installed = false
			return errors.Join(err, fmt.Errorf("install deny-only Service policy: %w", closeErr))
		}
		w.installed = true
		w.last = nil
		w.lastDNS = nil
		return err
	}
	return nil
}

func (w *Watcher) apply(ctx context.Context) error {
	all := labels.Everything()
	tenants, err := w.tenants.Lister().List(all)
	if err != nil {
		return fmt.Errorf("list Tenants: %w", err)
	}
	namespaces, err := w.namespaces.Lister().List(all)
	if err != nil {
		return fmt.Errorf("list namespaces: %w", err)
	}
	services, err := w.services.Lister().List(all)
	if err != nil {
		return fmt.Errorf("list Services: %w", err)
	}
	slices, err := w.slices.Lister().List(all)
	if err != nil {
		return fmt.Errorf("list EndpointSlices: %w", err)
	}
	pods, err := w.pods.Lister().List(all)
	if err != nil {
		return fmt.Errorf("list Pods: %w", err)
	}
	var allocations map[string]*networkingv1.IPAddress
	if w.addresses != nil {
		addresses, err := w.addresses.Lister().List(all)
		if err != nil {
			return fmt.Errorf("list Service IP addresses: %w", err)
		}
		allocations = indexAddressAllocations(addresses)
	}
	local := w.localPods()
	policies := Compile(w.serviceCIDR, tenants, namespaces, services, slices, pods, local)
	dns := CompileDNS(w.serviceCIDR, tenants, namespaces, services, slices, pods, local)
	servicesByIP, _, _ := indexServices(services)
	tenantsByName, _ := indexOwnership(tenants, nil)
	policies = bindAllocations(policies, servicesByIP, tenantsByName, allocations)
	dns.Policies = bindAllocations(dns.Policies, servicesByIP, tenantsByName, allocations)
	combined := append(policies, dns.Policies...)
	dnsChanged := !w.installed || !reflect.DeepEqual(w.lastDNS, dns.Backends)
	if !dnsChanged && reflect.DeepEqual(w.last, combined) {
		return nil
	}
	if dnsChanged {
		// Withdraw DNS and API grants before removing their TC identities, and
		// publish new TC identities before granting access to their VIPs.
		if w.installed && len(w.lastDNS) != 0 {
			if err := w.replace(ctx, policies); err != nil {
				return err
			}
		}
		if err := w.replaceDNS(dns.Backends); err != nil {
			return fmt.Errorf("replace route permissions for CoreDNS backends: %w", err)
		}
	}
	if err := w.replace(ctx, combined); err != nil {
		return err
	}
	w.installed = true
	w.last = combined
	w.lastDNS = dns.Backends
	return nil
}
