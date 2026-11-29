package servicepolicy

import (
	"context"
	"net/netip"
	"testing"
	"time"

	tenantfake "github/misokube/pkg/generated/clientset/versioned/fake"
	tenantinformers "github/misokube/pkg/generated/informers/externalversions"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/informers"
	kubefake "k8s.io/client-go/kubernetes/fake"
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
		core.Core().V1().Pods(), core.Discovery().V1().EndpointSlices(),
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
