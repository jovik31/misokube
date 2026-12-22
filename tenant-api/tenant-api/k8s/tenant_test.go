package k8s

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestAssignmentBeforeProvisioning(t *testing.T) {
	for _, tc := range []struct {
		name           string
		observed       int64
		deleting, want bool
	}{
		{"current", 2, false, true},
		{"stale", 1, false, false},
		{"unreported", 0, false, false},
		{"terminating", 2, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			condition := map[string]any{"type": "Assigned", "status": "True"}
			if tc.observed != 0 {
				condition["observedGeneration"] = tc.observed
			}
			obj := &unstructured.Unstructured{Object: map[string]any{"status": map[string]any{"conditions": []any{condition}}}}
			obj.SetGeneration(2)
			if tc.deleting {
				now := metav1.Now()
				obj.SetDeletionTimestamp(&now)
			}
			if got := tenantAssigned(obj); got != tc.want {
				t.Errorf("assigned=%t, want %t", got, tc.want)
			}
		})
	}
}

func testProvisioning(t *testing.T, client *fake.Clientset) *Provisioning {
	t.Helper()
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "misokube-blue", UID: "ns-1",
		Labels:      map[string]string{namespaceManaged: "true", namespaceTenantLabel: "blue", podSecurityEnforce: "restricted"},
		Annotations: map[string]string{vclusterAnnotation: "blue"}}}
	if _, err := client.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	tenant := &unstructured.Unstructured{Object: map[string]any{
		"kind": "Tenant", "apiVersion": "misokube.com/v1",
		"metadata": map[string]any{"name": "blue", "uid": "tenant-1", "generation": int64(2)},
		"spec":     map[string]any{"zones": int64(1)},
		"status":   map[string]any{"conditions": []any{map[string]any{"type": "Assigned", "status": "True", "observedGeneration": int64(2)}}},
	}}
	dyn := dynfake.NewSimpleDynamicClient(runtime.NewScheme(), tenant)
	p, err := NewProvisioning(ctx, client, dyn, "blue")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.EnsureTenant(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := p.WaitTenantAssigned(ctx, time.Second); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestProvisioningRejectsChangedTarget(t *testing.T) {
	for _, state := range []string{"tenant-replaced", "tenant-deleting", "tenant-removed", "namespace-replaced", "namespace-deleting", "generation", "zones", "assignment"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			client := fake.NewSimpleClientset()
			p := testProvisioning(t, client)
			tenant, err := p.tenants.Get(ctx, p.name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			ns, err := client.CoreV1().Namespaces().Get(ctx, p.namespace, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			now := metav1.Now()
			switch state {
			case "tenant-replaced":
				tenant.SetUID("tenant-2")
			case "tenant-deleting":
				tenant.SetDeletionTimestamp(&now)
			case "namespace-replaced":
				ns.UID = "ns-2"
			case "namespace-deleting":
				ns.DeletionTimestamp = &now
			case "generation":
				tenant.SetGeneration(3)
			case "zones":
				if err := unstructured.SetNestedField(tenant.Object, int64(2), "spec", "zones"); err != nil {
					t.Fatal(err)
				}
			case "assignment":
				delete(tenant.Object, "status")
			}
			if _, err := client.CoreV1().Namespaces().Update(ctx, ns, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			if state == "tenant-removed" {
				if err := p.tenants.Delete(ctx, p.name, metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			} else if _, err := p.tenants.Update(ctx, tenant, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			if state != "assignment" && !errors.Is(p.WaitTenantAssigned(ctx, time.Second), ErrProvisioningChanged) {
				t.Fatal("polling did not stop on changed object")
			}
			if _, err := p.WaitVClusterReady(ctx, time.Second); !errors.Is(err, ErrProvisioningChanged) {
				t.Fatalf("readiness error: %v", err)
			}
			if data, err := p.GetVClusterKubeconfig(ctx, "https://test.invalid"); data != "" || !errors.Is(err, ErrProvisioningChanged) {
				t.Fatalf("credential error: %v", err)
			}
			for _, a := range client.Actions() {
				if a.GetResource().Resource == "secrets" {
					t.Fatal("read secret after target changed")
				}
			}
			if state == "tenant-deleting" {
				next := &Provisioning{client: client, tenants: p.tenants, name: p.name, namespace: p.namespace, namespaceUID: p.namespaceUID}
				if err := next.EnsureTenant(ctx, 2); !errors.Is(err, ErrProvisioningChanged) {
					t.Fatalf("update during deletion: %v", err)
				}
			}
		})
	}
}

func TestCredentialReadRevalidatesRegistration(t *testing.T) {
	for _, replace := range []bool{false, true} {
		client := fake.NewSimpleClientset()
		p := testProvisioning(t, client)
		client.PrependReactor("get", "secrets", func(ktesting.Action) (bool, runtime.Object, error) {
			if replace {
				ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: p.namespace, UID: "ns-2", Labels: map[string]string{namespaceManaged: "true", namespaceTenantLabel: "blue", podSecurityEnforce: "restricted"}, Annotations: map[string]string{vclusterAnnotation: "blue"}}}
				if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("namespaces"), ns, ""); err != nil {
					t.Fatal(err)
				}
			}
			return true, &corev1.Secret{Data: map[string][]byte{"config": []byte("apiVersion: v1\nkind: Config\n")}}, nil
		})
		data, err := p.GetVClusterKubeconfig(context.Background(), "https://test.invalid")
		if replace && (data != "" || !errors.Is(err, ErrProvisioningChanged)) {
			t.Fatalf("credential not withheld, error=%v", err)
		}
		if !replace && (data == "" || err != nil) {
			t.Fatalf("valid credential not returned, error=%v", err)
		}
	}
}

func TestInstallVerifiesTargetEvenOnHelmFailure(t *testing.T) {
	ctx := context.Background()
	failed := errors.New("helm failed")
	for _, tc := range []struct {
		name           string
		before, during bool
		runErr, want   error
	}{
		{"success", false, false, nil, nil},
		{"ordinary failure", false, false, failed, failed},
		{"before Helm", true, false, nil, ErrProvisioningChanged},
		{"during Helm", false, true, nil, ErrProvisioningChanged},
		{"during failed Helm", false, true, failed, ErrProvisioningChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := testProvisioning(t, fake.NewSimpleClientset())
			remove := func() {
				if err := p.tenants.Delete(ctx, p.name, metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.before {
				remove()
			}
			called := false
			err := p.runInstall(ctx, ctx, func() error {
				called = true
				if tc.during {
					remove()
				}
				return tc.runErr
			})
			if called == tc.before || !errors.Is(err, tc.want) {
				t.Fatalf("Helm called=%t, error=%v, want %v", called, err, tc.want)
			}
		})
	}
}
