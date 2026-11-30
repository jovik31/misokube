package servicepolicy

import (
	"context"
	"net/netip"
	"reflect"
	"testing"
	"time"

	tenantfake "github/misokube/pkg/generated/clientset/versioned/fake"
	tenantinformers "github/misokube/pkg/generated/informers/externalversions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	networkinginformers "k8s.io/client-go/informers/networking/v1"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

func TestWatcherWithdrawsPolicyOnEndpointSliceDeletion(t *testing.T) {
	f := newPolicyFixture()
	objects := []runtime.Object{f.service, f.slice}
	for _, ns := range f.namespaces {
		objects = append(objects, ns)
	}
	for _, pod := range f.pods {
		objects = append(objects, pod)
	}
	client := kubefake.NewSimpleClientset(objects...)
	core := informers.NewSharedInformerFactory(client, 0)
	tenants := tenantinformers.NewSharedInformerFactory(tenantfake.NewSimpleClientset(f.tenants[0], f.tenants[1]), 0)
	policies := make(chan []TenantPolicy, 4)
	w, err := NewWatcher(klog.Background(), netip.MustParsePrefix("10.96.0.0/12"),
		tenants.MIsoKube().V1().Tenants(), core.Core().V1().Namespaces(), core.Core().V1().Services(),
		core.Core().V1().Pods(), core.Discovery().V1().EndpointSlices(), nil,
		func() []LocalPod { return f.locals },
		func(ctx context.Context, policy []TenantPolicy) error {
			select {
			case policies <- policy:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
		func([]netip.Addr) error { return nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	core.Start(ctx.Done())
	tenants.Start(ctx.Done())
	watchErr := make(chan error, 1)
	go func() { watchErr <- w.Run(ctx) }()
	select {
	case <-w.Ready():
	case err := <-watchErr:
		t.Fatalf("watcher stopped before readiness: %v", err)
	case <-ctx.Done():
		t.Fatal("watcher did not become ready")
	}
	if policy := <-policies; len(policy) != 1 || len(policy[0].Backends) != 1 {
		t.Fatalf("initial policy = %+v", policy)
	}
	if err := client.DiscoveryV1().EndpointSlices(f.slice.Namespace).Delete(ctx, f.slice.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case policy := <-policies:
		if len(policy) != 0 {
			t.Fatalf("policy after EndpointSlice removal = %+v, want no grants", policy)
		}
	case <-ctx.Done():
		t.Fatal("watcher did not withdraw the backend")
	}
	cancel()
	if err := <-watchErr; err != nil {
		t.Fatal(err)
	}
}

func TestWatcherReplacesIdenticalTupleAfterAllocationChanges(t *testing.T) {
	for _, test := range []struct {
		name   string
		modern bool
	}{
		{name: "service replaced without IPAddress API"},
		{name: "address object replaced while Service UID matches", modern: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newPolicyFixture()
			core := informers.NewSharedInformerFactory(kubefake.NewSimpleClientset(), 0)
			tenants := tenantinformers.NewSharedInformerFactory(tenantfake.NewSimpleClientset(), 0).MIsoKube().V1().Tenants()
			namespaces := core.Core().V1().Namespaces()
			services := core.Core().V1().Services()
			pods := core.Core().V1().Pods()
			slices := core.Discovery().V1().EndpointSlices()
			var addresses networkinginformers.IPAddressInformer
			if test.modern {
				addresses = core.Networking().V1().IPAddresses()
			}
			var installed [][]TenantPolicy
			w, err := NewWatcher(klog.Background(), netip.MustParsePrefix("10.96.0.0/12"),
				tenants, namespaces, services, pods, slices, addresses,
				func() []LocalPod { return f.locals },
				func(_ context.Context, policy []TenantPolicy) error {
					installed = append(installed, policy)
					return nil
				},
				func([]netip.Addr) error { return nil },
			)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(w.queue.ShutDown)

			update := func(informer cache.SharedIndexInformer, obj any) {
				t.Helper()
				if err := informer.GetStore().Update(obj); err != nil {
					t.Fatal(err)
				}
			}
			for _, tenant := range f.tenants {
				update(tenants.Informer(), tenant)
			}
			for _, ns := range f.namespaces {
				update(namespaces.Informer(), ns)
			}
			for _, pod := range f.pods {
				update(pods.Informer(), pod)
			}
			update(services.Informer(), f.service)
			update(slices.Informer(), f.slice)
			address := fixtureIPAddress(f.service)
			if addresses != nil {
				update(addresses.Informer(), address)
			}
			if err := w.apply(context.Background()); err != nil {
				t.Fatal(err)
			}

			// Replace the informer snapshots without an intervening reconcile.
			// The final source and endpoint IP/port tuples remain unchanged.
			before := allocationIdentity{ServiceUID: f.service.UID, Tenant: "blue", TenantUID: "blue"}
			after := before
			if addresses == nil {
				service := f.service.DeepCopy()
				service.UID = "replacement-service"
				slice := f.slice.DeepCopy()
				slice.OwnerReferences[0].UID = service.UID
				update(services.Informer(), service)
				update(slices.Informer(), slice)
				after.ServiceUID = service.UID
			} else {
				before.AddressUID = address.UID
				replacement := address.DeepCopy()
				replacement.UID = "replacement-address"
				update(addresses.Informer(), replacement)
				after.AddressUID = replacement.UID
			}
			if err := w.apply(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(installed) != 2 {
				t.Fatalf("installed %d policies, want one before and one after reuse", len(installed))
			}
			want := f.compile()
			for index, identity := range []allocationIdentity{before, after} {
				want[0].Backends[0].allocation = identity
				if !reflect.DeepEqual(installed[index], want) {
					t.Errorf("installed[%d] = %+v, want %+v", index, installed[index], want)
				}
			}
		})
	}
}
