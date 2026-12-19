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
	replace  func(context.Context, Policy) error
	renewed  int
	renewErr error
}

func (g *testPolicyGuard) Replace(ctx context.Context, policy Policy) (map[string]struct{}, error) {
	return nil, g.replace(ctx, policy)
}

func (g *testPolicyGuard) Renew(context.Context, []Source) error {
	g.renewed++
	return g.renewErr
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

type testHeartbeat struct {
	prepare func() error
	renew   func(time.Time) error
}

func (p testHeartbeat) Prepare(context.Context) error                  { return p.prepare() }
func (p testHeartbeat) Renew(_ context.Context, began time.Time) error { return p.renew(began) }

func TestWorkerFencesAndRebuildsAfterFailure(t *testing.T) {
	for _, failure := range []string{"read", "rules", "direct", "heartbeat"} {
		t.Run(failure, func(t *testing.T) {
			f := newPolicyFixture()
			f.pods[0].Spec.NodeName = "local"
			input := policyInputs{nodeName: "local", tenants: f.tenants, namespaces: f.namespaces, pods: f.pods,
				services: []*corev1.Service{f.service}, slices: []*discoveryv1.EndpointSlice{f.slice}}
			fault := errors.New("unavailable")
			var failing bool
			var service, direct bool
			var heartbeats, clears, installs int
			guard := &testPolicyGuard{replace: func(ctx context.Context, p Policy) error {
				if err := ctx.Err(); err != nil {
					t.Fatal(err)
				}
				service = len(p.Services) > 0
				if service {
					installs++
				} else {
					clears++
				}
				return nil
			}}
			read := func(context.Context) (policyInputs, error) {
				if failing && failure == "read" {
					return input, fault
				}
				return input, nil
			}
			w, err := newWatcher(klog.Background(), netip.MustParsePrefix("10.96.0.0/12"), read, nil,
				func() []LocalPod { return f.locals }, guard, func([]netip.Addr) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			w.replaceDirect = func(ids map[netip.Addr]string, deadline uint64) error {
				if deadline != 0 && failing && failure == "direct" {
					return fault
				}
				direct = deadline != 0 && ids[f.locals[0].IP] == "blue"
				return nil
			}
			w.heartbeat = testHeartbeat{prepare: func() error {
				if failure == "heartbeat" && failing && clears > 0 {
					return fault
				}
				return nil
			}, renew: func(began time.Time) error {
				if !service || !direct || began.IsZero() {
					t.Fatal("heartbeat before policy publication")
				}
				if failing && failure == "heartbeat" {
					return fault
				}
				heartbeats++
				return nil
			}}
			if w.AttachmentEpoch() != 0 {
				t.Fatal("admitted before first snapshot")
			}
			ctx := t.Context()
			if err := w.reconcile(ctx); err != nil || w.AttachmentEpoch() == 0 || heartbeats != 1 {
				t.Fatalf("startup: %v", err)
			}
			initialEpoch := w.AttachmentEpoch()
			failing = true
			if failure == "rules" {
				guard.renewErr = fault
			}
			for range 2 {
				if err := w.reconcile(ctx); !errors.Is(err, fault) {
					t.Fatalf("expected injected failure, got %v", err)
				}
				if w.AttachmentEpoch() != 0 || service || direct || heartbeats != 1 || w.installed || clears == 0 {
					t.Fatalf("fence failed: service=%t direct=%t heartbeats=%d clears=%d", service, direct, heartbeats, clears)
				}
				if failure == "rules" {
					break
				}
			}
			if failure == "heartbeat" && (installs != 1 || clears != 1) {
				t.Fatal("republished rules despite failed heartbeat preflight")
			}
			if failure == "read" && (guard.renewed != 0 || clears != 1) {
				t.Fatal("failed read renewed or repeatedly cleared rules")
			}
			failing = false
			guard.renewErr = nil
			previous := installs
			if err := w.reconcile(ctx); err != nil || w.AttachmentEpoch() == 0 || heartbeats != 2 || installs != previous+1 || w.AttachmentEpoch() == initialEpoch {
				t.Fatalf("expected a full rebuild before admitting after recovery: %v", err)
			}
			recovered := w.AttachmentEpoch()
			if err := w.reconcile(ctx); err != nil || w.AttachmentEpoch() != recovered || heartbeats != 3 {
				t.Fatalf("normal renewal interrupted a valid ADD: %v", err)
			}
		})
	}
}

func TestWithdrawalRetriesEveryFailedCleanup(t *testing.T) {
	failure := errors.New("read failed")
	cleanup := errors.New("direct cleanup failed")
	var dns, service, direct int
	guard := &testPolicyGuard{replace: func(ctx context.Context, p Policy) error {
		service++
		if ctx.Err() != nil || !reflect.DeepEqual(p, Policy{}) {
			t.Fatal("expected independent deny-only transaction")
		}
		return nil
	}}
	w, err := newWatcher(klog.Background(), netip.MustParsePrefix("10.96.0.0/12"),
		func(context.Context) (policyInputs, error) { return policyInputs{}, failure }, nil, nil, guard,
		func(ips []netip.Addr) error { dns++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	w.replaceDirect = func(ids map[netip.Addr]string, deadline uint64) error {
		direct++
		if deadline != 0 || len(ids) != 0 {
			t.Fatal("did not clear direct identities")
		}
		if direct == 1 {
			return cleanup
		}
		return nil
	}
	w.attachment.Store(&attachmentWindow{since: 1, until: 1})
	if w.AttachmentEpoch() != 0 {
		t.Fatal("stale policy allowed attachment")
	}
	if err := w.reconcile(t.Context()); !errors.Is(err, failure) || !errors.Is(err, cleanup) {
		t.Fatalf("missing failures: %v", err)
	}
	for range 2 {
		if err := w.reconcile(t.Context()); !errors.Is(err, failure) || errors.Is(err, cleanup) {
			t.Fatalf("retry failed: %v", err)
		}
	}
	if dns != 2 || service != 2 || direct != 2 || !w.fenced || w.AttachmentEpoch() != 0 {
		t.Fatalf("withdrawal counts: %d %d %d", dns, service, direct)
	}
}

func TestSnapshotRefusesReplacementWorker(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker", UID: "new"}}
	r := SnapshotReader{Kubernetes: kubefake.NewSimpleClientset(node), Tenants: tenantfake.NewSimpleClientset(), NodeName: node.Name, NodeUID: "previous"}
	if _, err := r.read(t.Context()); err == nil {
		t.Fatal("old agent renewed policy for replacement worker")
	}
	r.NodeUID = node.UID
	if _, err := r.read(t.Context()); err != nil {
		t.Fatal(err)
	}
}
