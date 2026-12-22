package tenantcontroller

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	v1 "github/misokube/pkg/api/misokube.com/v1"
	tenantsfake "github/misokube/pkg/generated/clientset/versioned/fake"
	listers "github/misokube/pkg/generated/listers/misokube.com/v1"
	"github/misokube/pkg/tenantmeta"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"
)

func lifecycleTenant() *v1.Tenant {
	return &v1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name: "blue", UID: "original", ResourceVersion: "1", Generation: 1,
			Finalizers: []string{tenantFinalizer},
		},
		Spec: v1.TenantSpec{Zones: 1},
	}
}

// The fake tracker does not enforce conditional merge patches.
func checkPatchIdentity(t *testing.T, a clienttesting.Action, want metav1.ObjectMeta) {
	t.Helper()
	p := a.(clienttesting.PatchAction)
	var obj metav1.PartialObjectMetadata
	if err := json.Unmarshal(p.GetPatch(), &obj); err != nil {
		t.Fatal(err)
	}
	if p.GetPatchType() != types.MergePatchType || obj.UID != want.UID || obj.ResourceVersion != want.ResourceVersion {
		t.Fatalf("patch lacks live UID %q and resourceVersion %q: %s", want.UID, want.ResourceVersion, p.GetPatch())
	}
}

func TestFinalizerConflictPreservesConcurrentController(t *testing.T) {
	for _, operation := range []string{"add", "remove"} {
		t.Run(operation, func(t *testing.T) {
			seen := lifecycleTenant()
			if operation == "add" {
				seen.Finalizers = nil
			} else {
				now := metav1.Now()
				seen.DeletionTimestamp = &now
			}
			// One controller wrote after the informer snapshot. A second
			// writes after our live GET, forcing a retry.
			live := seen.DeepCopy()
			live.ResourceVersion = "2"
			const first = "example.org/first"
			const other = "example.org/archive"
			live.Finalizers = append(live.Finalizers, first)
			if operation == "remove" {
				live.Finalizers = append(live.Finalizers, other)
			}
			client := tenantsfake.NewSimpleClientset(live.DeepCopy())
			c := &Controller{misokube: client}
			patches := 0
			client.PrependReactor("patch", "tenants", func(a clienttesting.Action) (bool, runtime.Object, error) {
				patches++
				checkPatchIdentity(t, a, live.ObjectMeta)
				if patches > 1 {
					return false, nil, nil
				}
				if operation == "add" {
					live.Finalizers = append(live.Finalizers, other)
				} else {
					// Once deletion starts, other controllers may only remove entries.
					live.Finalizers = slices.Delete(live.Finalizers, 2, 3)
				}
				live.ResourceVersion = "3"
				if err := client.Tracker().Update(v1.SchemeGroupVersion.WithResource("tenants"), live, ""); err != nil {
					t.Fatal(err)
				}
				return true, nil, apierrors.NewConflict(v1.Resource("tenants"), seen.Name, errors.New("concurrent finalizer"))
			})
			if err := c.setFinalizer(t.Context(), seen, operation == "add"); err != nil {
				t.Fatal(err)
			}
			after, err := client.MIsoKubeV1().Tenants().Get(t.Context(), seen.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			want := []string{first}
			if operation == "add" {
				want = append(want, other, tenantFinalizer)
			}
			if patches != 2 || !slices.Equal(after.Finalizers, want) {
				t.Fatalf("patches=%d, finalizers=%v, want %v", patches, after.Finalizers, want)
			}
		})
	}
}

func TestFinalizerRejectsReplacementAndDeletionDuringAcquisition(t *testing.T) {
	now := metav1.Now()
	for _, name := range []string{"replacement on add", "replacement on remove", "deletion on add"} {
		t.Run(name, func(t *testing.T) {
			seen := lifecycleTenant()
			add := name != "replacement on remove"
			if add {
				seen.Finalizers = nil
			} else {
				seen.DeletionTimestamp = &now
			}
			live := seen.DeepCopy()
			if name == "deletion on add" {
				live.DeletionTimestamp = &now
			} else {
				live.UID = "replacement"
			}
			client := tenantsfake.NewSimpleClientset(live)
			c := &Controller{misokube: client}
			if err := c.setFinalizer(t.Context(), seen, add); err == nil {
				t.Fatal("stale finalizer change succeeded")
			}
			for _, a := range client.Actions() {
				if a.GetVerb() != "get" {
					t.Fatalf("stale work mutated a Tenant: %s", a.GetVerb())
				}
			}
		})
	}
}

func TestStatusConflictRechecksTenant(t *testing.T) {
	now := metav1.Now()
	for name, change := range map[string]func(*v1.Tenant){
		"recreated":      func(live *v1.Tenant) { live.UID = "replacement" },
		"deleting":       func(live *v1.Tenant) { live.DeletionTimestamp = &now },
		"resized":        func(live *v1.Tenant) { live.Generation++; live.Spec.Zones++ },
		"lost finalizer": func(live *v1.Tenant) { live.Finalizers = nil },
	} {
		t.Run(name, func(t *testing.T) {
			seen := lifecycleTenant()
			client := tenantsfake.NewSimpleClientset(seen.DeepCopy())
			c := &Controller{misokube: client}
			updates := 0
			client.PrependReactor("update", "tenants", func(a clienttesting.Action) (bool, runtime.Object, error) {
				updates++
				sent := a.(clienttesting.UpdateAction).GetObject().(*v1.Tenant)
				if a.GetSubresource() != "status" || sent.UID != seen.UID || sent.ResourceVersion != seen.ResourceVersion || updates != 1 {
					t.Fatalf("unexpected status update %d: %+v", updates, sent)
				}
				live := seen.DeepCopy()
				live.ResourceVersion = "2"
				change(live)
				if err := client.Tracker().Update(v1.SchemeGroupVersion.WithResource("tenants"), live, ""); err != nil {
					t.Fatal(err)
				}
				return true, nil, apierrors.NewConflict(v1.Resource("tenants"), seen.Name, errors.New("tenant changed"))
			})
			result := assignmentResult{ready: true, reason: "Assigned", nodes: []*corev1.Node{readyNode("worker")}}
			if err := c.updateTenantStatus(t.Context(), seen, result); err != nil || updates != 1 {
				t.Fatalf("status updates=%d, err=%v", updates, err)
			}
		})
	}
}

func TestNodeAssignmentChecksTenantAndNodeIdentity(t *testing.T) {
	now := metav1.Now()
	replaceTenant := func(tenant *v1.Tenant, _ *corev1.Node) { tenant.UID = "replacement" }
	for _, tc := range []struct {
		name    string
		cleanup bool
		change  func(*v1.Tenant, *corev1.Node)
	}{
		{"assign", false, nil},
		{"cleanup", true, nil},
		{"node replaced", false, func(_ *v1.Tenant, node *corev1.Node) { node.UID = "replacement" }},
		{"tenant replaced", false, replaceTenant},
		{"resized", false, func(tenant *v1.Tenant, _ *corev1.Node) { tenant.Generation++; tenant.Spec.Zones++ }},
		{"deleting", false, func(tenant *v1.Tenant, _ *corev1.Node) { tenant.DeletionTimestamp = &now }},
		{"replaced during cleanup", true, replaceTenant},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen := lifecycleTenant()
			node := readyNode("worker")
			node.UID, node.ResourceVersion = "worker-id", "1"
			key, err := tenantmeta.NodeTenantLabel(seen.Name)
			if err != nil {
				t.Fatal(err)
			}
			if tc.cleanup {
				seen.DeletionTimestamp = &now
				node.Labels[key] = "true"
			}
			live, current := seen.DeepCopy(), node.DeepCopy()
			current.ResourceVersion = "2"
			current.Labels["another.example.com/keep"] = "true"
			if tc.change != nil {
				tc.change(live, current)
			}
			host := fake.NewClientset(current)
			c := &Controller{kube: host, misokube: tenantsfake.NewSimpleClientset(live)}
			patches := 0
			host.PrependReactor("patch", "nodes", func(a clienttesting.Action) (bool, runtime.Object, error) {
				patches++
				checkPatchIdentity(t, a, current.ObjectMeta)
				return false, nil, nil
			})
			err = c.patchNodeTenantLabel(t.Context(), seen, node, key, !tc.cleanup)
			if tc.change != nil {
				if err == nil || patches != 0 {
					t.Fatalf("stale work: patches=%d err=%v", patches, err)
				}
				return
			}
			if err != nil || patches != 1 {
				t.Fatalf("patches=%d err=%v", patches, err)
			}
			got, err := host.CoreV1().Nodes().Get(t.Context(), node.Name, metav1.GetOptions{})
			if err != nil || tenantmeta.HasTenant(got.Labels, seen.Name) == tc.cleanup || got.Labels["another.example.com/keep"] != "true" {
				t.Fatalf("unexpected Node after patch: %+v, %v", got, err)
			}
		})
	}
}

func TestReconcileSkipsUnrepresentableTenantBeforeAddingFinalizer(t *testing.T) {
	tenant := lifecycleTenant()
	tenant.Name = strings.Repeat("a", 57)
	tenant.Finalizers = nil
	index := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	if err := index.Add(tenant); err != nil {
		t.Fatal(err)
	}
	client := tenantsfake.NewSimpleClientset(tenant.DeepCopy())
	c := &Controller{logger: klog.Background(), tenantLister: listers.NewTenantLister(index), misokube: client}
	if err := c.reconcileKey(t.Context(), tenant.Name); err != nil {
		t.Fatal(err)
	}
	if len(client.Actions()) != 0 {
		t.Fatalf("unexpected actions for invalid tenant: %v", client.Actions())
	}
}

func TestLegacyTenantDeletionWaitsForDependents(t *testing.T) {
	now := metav1.Now()
	tenant := lifecycleTenant()
	tenant.Name = strings.Repeat("a", 57)
	tenant.DeletionTimestamp = &now
	tenant.Finalizers = append(tenant.Finalizers, "other.example.com/cleanup")
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "legacy", Labels: map[string]string{tenantmeta.NamespaceTenantLabel: tenant.Name},
	}}
	host := fake.NewClientset(ns)
	client := tenantsfake.NewSimpleClientset(tenant.DeepCopy())
	c := &Controller{
		kube: host, pods: newKubePodReader(host), misokube: client, logger: klog.Background(),
		queue: workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]()),
	}
	defer c.queue.ShutDown()
	check := func(want []string) {
		t.Helper()
		if err := c.reconcileDelete(t.Context(), tenant); err != nil {
			t.Fatal(err)
		}
		got, err := client.MIsoKubeV1().Tenants().Get(t.Context(), tenant.Name, metav1.GetOptions{})
		if err != nil || !slices.Equal(got.Finalizers, want) {
			t.Fatalf("want finalizers %v, got %+v err=%v", want, got, err)
		}
	}
	check(tenant.Finalizers)
	if err := host.CoreV1().Namespaces().Delete(t.Context(), ns.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	host.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("pod list failed")
	})
	if err := c.reconcileDelete(t.Context(), tenant); err == nil {
		t.Fatal("legacy cleanup did not fail closed on Pod list error")
	}
	c.pods = newKubePodReader(fake.NewClientset())
	check([]string{"other.example.com/cleanup"})
}
