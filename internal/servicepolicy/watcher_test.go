package servicepolicy

import (
	"context"
	"errors"
	"net/netip"
	"reflect"
	"testing"
	"time"

	tenantfake "github/misokube/pkg/generated/clientset/versioned/fake"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
)

type testPolicyGuard struct {
	replace func(context.Context, Policy) error
	renewed int
}

func (g *testPolicyGuard) Replace(ctx context.Context, policy Policy) (map[string]struct{}, error) {
	return nil, g.replace(ctx, policy)
}

func (g *testPolicyGuard) Renew(context.Context, []Source) error {
	g.renewed++
	return nil
}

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
	sliceInformer := core.Discovery().V1().EndpointSlices().Informer()
	reader := SnapshotReader{Kubernetes: client, Tenants: tenantfake.NewSimpleClientset(f.tenants[0], f.tenants[1])}
	policies := make(chan Policy, 4)
	guard := &testPolicyGuard{replace: func(ctx context.Context, policy Policy) error {
		select {
		case policies <- policy:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	w, err := newWatcher(klog.Background(), netip.MustParsePrefix("10.96.0.0/12"),
		reader.read, []cache.SharedIndexInformer{sliceInformer},
		func() []LocalPod { return f.locals }, guard, func([]netip.Addr) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	core.Start(ctx.Done())
	watchErr := make(chan error, 1)
	go func() { watchErr <- w.Run(ctx) }()
	select {
	case <-w.Ready():
	case err := <-watchErr:
		t.Fatalf("watcher stopped before readiness: %v", err)
	case <-ctx.Done():
		t.Fatal("watcher did not become ready")
	}
	if policy := <-policies; len(policy.Services) != 1 || len(policy.Services[0].Backends) != 1 {
		t.Fatalf("initial policy = %+v", policy)
	}
	if !cache.WaitForCacheSync(ctx.Done(), sliceInformer.HasSynced) {
		t.Fatal("EndpointSlice informer did not sync")
	}
	if err := client.DiscoveryV1().EndpointSlices(f.slice.Namespace).Delete(ctx, f.slice.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case policy := <-policies:
		if len(policy.Services) != 0 {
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
			input := policyInputs{tenants: f.tenants, namespaces: f.namespaces, pods: f.pods}
			objects := kubefake.NewSimpleClientset(f.service, f.slice, fixtureIPAddress(f.service))
			reader := SnapshotReader{Kubernetes: objects, Tenants: tenantfake.NewSimpleClientset(f.tenants[0], f.tenants[1]), TrackAddresses: test.modern}
			read := func(ctx context.Context) (policyInputs, error) {
				current, err := reader.read(ctx)
				current.tenants, current.namespaces, current.pods = input.tenants, input.namespaces, input.pods
				return current, err
			}
			var installed [][]TenantPolicy
			guard := &testPolicyGuard{replace: func(_ context.Context, policy Policy) error {
				installed = append(installed, policy.Services)
				return nil
			}}
			w, err := newWatcher(klog.Background(), netip.MustParsePrefix("10.96.0.0/12"),
				read, nil, func() []LocalPod { return f.locals }, guard, func([]netip.Addr) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if err := w.reconcile(ctx); err != nil {
				t.Fatal(err)
			}

			before := allocationIdentity{ServiceUID: f.service.UID, Tenant: "blue", TenantUID: "blue"}
			after := before
			if test.modern {
				address := fixtureIPAddress(f.service)
				before.AddressUID = address.UID
				address.UID = "replacement-address"
				if _, err := objects.NetworkingV1().IPAddresses().Update(ctx, address, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				after.AddressUID = address.UID
			} else {
				service := f.service.DeepCopy()
				service.UID = "replacement-service"
				if _, err := objects.CoreV1().Services(service.Namespace).Update(ctx, service, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				slice := f.slice.DeepCopy()
				slice.OwnerReferences[0].UID = service.UID
				if _, err := objects.DiscoveryV1().EndpointSlices(slice.Namespace).Update(ctx, slice, metav1.UpdateOptions{}); err != nil {
					t.Fatal(err)
				}
				after.ServiceUID = service.UID
			}
			if err := w.reconcile(ctx); err != nil {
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

func TestFailedAuthoritativeReadDoesNotRenewLease(t *testing.T) {
	f := newPolicyFixture()
	input := policyInputs{tenants: f.tenants, namespaces: f.namespaces, pods: f.pods,
		services: []*corev1.Service{f.service}, slices: []*discoveryv1.EndpointSlice{f.slice}}
	apiErr := errors.New("API unavailable")
	var readErr error
	var installed int
	guard := &testPolicyGuard{replace: func(context.Context, Policy) error { installed++; return nil }}
	w, err := newWatcher(klog.Background(), netip.MustParsePrefix("10.96.0.0/12"),
		func(context.Context) (policyInputs, error) { return input, readErr }, nil,
		func() []LocalPod { return f.locals }, guard, func([]netip.Addr) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := w.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	readErr = apiErr
	if err := w.reconcile(ctx); !errors.Is(err, apiErr) {
		t.Fatalf("reconcile error = %v, want %v", err, apiErr)
	}
	if installed != 1 || guard.renewed != 0 {
		t.Fatalf("API failure changed or renewed policy: installs %d, renewals %d", installed, guard.renewed)
	}
	readErr = nil
	if err := w.reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if installed != 1 || guard.renewed != 1 {
		t.Fatalf("recovery should renew the identical snapshot: installs %d, renewals %d", installed, guard.renewed)
	}
}
