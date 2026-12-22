package webhook

import (
	"encoding/json"
	"strings"
	"testing"

	v1 "github/misokube/pkg/api/misokube.com/v1"
	"github/misokube/pkg/tenantmeta"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

func TestPodCleanupDuringTenantDeletion(t *testing.T) {
	now := metav1.Now()
	tenant := readyTenant("tenant-a", 1)
	tenant.DeletionTimestamp = &now
	server := newTestWebhookServer(tenant)
	old := tenantPod(tenant.Name)
	old.UID = "pod-uid"
	old.Spec.NodeName = "removed-worker"
	old.Finalizers = []string{"example.org/one", "example.org/two"}
	old.DeletionTimestamp = &now
	oldObject := podAdmissionRequest(t, old).Object
	for _, tc := range []struct {
		name    string
		change  func(*corev1.Pod)
		allowed bool
	}{
		{"remove one", func(*corev1.Pod) {}, true},
		{"remove last", func(p *corev1.Pod) { p.Finalizers = nil }, true},
		{"same finalizers", func(p *corev1.Pod) { p.Finalizers = old.Finalizers }, false},
		{"add new obligation", func(p *corev1.Pod) { p.Finalizers = []string{"example.org/three"} }, false},
		{"different UID", func(p *corev1.Pod) { p.UID = "another-pod" }, false},
		{"different node", func(p *corev1.Pod) { p.Spec.NodeName = "other" }, false},
		{"metadata", func(p *corev1.Pod) { p.Labels = map[string]string{"app": "different"} }, false},
		{"forged identity", func(p *corev1.Pod) { p.Labels = map[string]string{tenantmeta.PodTenantLabel: "red"} }, false},
		{"spec", func(p *corev1.Pod) { p.Spec.HostNetwork = true }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := old.DeepCopy()
			next.Finalizers = next.Finalizers[1:]
			tc.change(next)
			req := podAdmissionRequest(t, next)
			req.Operation, req.OldObject = admissionv1.Update, oldObject
			resp, err := server.admitPod(t.Context(), req)
			if err != nil || resp.Allowed != tc.allowed || resp.PatchType != nil || len(resp.Patch) != 0 {
				t.Fatalf("allowed=%t wanted, got %+v err=%v", tc.allowed, resp, err)
			}
		})
	}
}

func TestTerminatingNamespaceRejectsPodButAllowsFinalizerRemoval(t *testing.T) {
	now := metav1.Now()
	for _, name := range []string{"timestamp", "phase", "legacy invalid binding"} {
		t.Run(name, func(t *testing.T) {
			server := newTestWebhookServer(readyTenant("tenant-a", 1))
			pod := tenantPod("tenant-a")
			namespaces := server.kubernetesClientset.CoreV1().Namespaces()
			ns, err := namespaces.Get(t.Context(), pod.Namespace, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "timestamp":
				ns.DeletionTimestamp = &now
			case "phase":
				ns.Status.Phase = corev1.NamespaceTerminating
			case "legacy invalid binding":
				ns.Labels[tenantmeta.NamespaceTenantLabel] = strings.Repeat("x", 57)
			}
			if _, err := namespaces.Update(t.Context(), ns, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			got, err := server.admitPod(t.Context(), podAdmissionRequest(t, pod))
			if err != nil || got.Allowed {
				t.Fatalf("unexpected CREATE result: %+v %v", got, err)
			}
			pod.UID = "existing"
			pod.DeletionTimestamp = &now
			pod.Finalizers = []string{"example.org/cleanup"}
			old := podAdmissionRequest(t, pod).Object
			pod.Finalizers = nil
			req := podAdmissionRequest(t, pod)
			req.Operation, req.OldObject = admissionv1.Update, old
			got, err = server.admitPod(t.Context(), req)
			if err != nil || !got.Allowed || got.PatchType != nil {
				t.Fatalf("unexpected cleanup result: %+v %v", got, err)
			}
		})
	}
}

func TestPodCreateRequiresLiveTenantWithCurrentAssignment(t *testing.T) {
	now := metav1.Now()
	for _, tc := range []struct {
		name       string
		generation int64
		deletion   *metav1.Time
		allowed    bool
	}{
		{"assigned", 1, nil, true},
		{"deleting", 1, &now, false},
		{"missing generation", 0, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tenant := readyTenant("tenant-a", tc.generation)
			tenant.DeletionTimestamp = tc.deletion
			server := newTestWebhookServer(tenant)
			got, err := server.admitPod(t.Context(), podAdmissionRequest(t, tenantPod(tenant.Name)))
			if err != nil || got.Allowed != tc.allowed || (!tc.allowed && got.Result.Message != tenantNotAssigned) {
				t.Fatalf("unexpected CREATE result: %+v %v", got, err)
			}
		})
	}
}

func TestDirectTenantNameAdmission(t *testing.T) {
	server := newTestWebhookServer()
	encode := func(tenant *v1.Tenant) runtime.RawExtension {
		t.Helper()
		raw, err := json.Marshal(tenant)
		if err != nil {
			t.Fatal(err)
		}
		return runtime.RawExtension{Raw: raw}
	}
	for _, name := range []string{tenantmeta.DefaultTenant, strings.Repeat("x", 56), strings.Repeat("x", 57)} {
		tenant := &v1.Tenant{ObjectMeta: metav1.ObjectMeta{Name: name, UID: "original"}, Spec: v1.TenantSpec{Zones: 1}}
		req := &admissionv1.AdmissionRequest{Operation: admissionv1.Create, Object: encode(tenant)}
		resp, err := server.validateTenant(t.Context(), req)
		if err != nil || resp.Allowed != (len(name) <= 56) {
			t.Fatalf("CREATE %q result: %+v, %v", name, resp, err)
		}

		now := metav1.Now()
		tenant.DeletionTimestamp = &now
		tenant.Finalizers = []string{"example.org/cleanup"}
		req.Operation, req.OldObject = admissionv1.Update, encode(tenant)
		tenant.Finalizers = nil
		req.Object = encode(tenant)
		resp, err = server.validateTenant(t.Context(), req)
		if err != nil || !resp.Allowed {
			t.Fatalf("finalizer removal %q result: %+v, %v", name, resp, err)
		}
	}
}
