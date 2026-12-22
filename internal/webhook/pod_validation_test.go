package webhook

import (
	"context"
	"encoding/json"
	"testing"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	misokubefake "github/misokube/pkg/generated/clientset/versioned/fake"
	"github/misokube/pkg/tenantmeta"

	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

func TestAdmitPodAllowsDefaultTenant(t *testing.T) {
	server := newTestWebhookServer()

	request := podAdmissionRequest(
		t,
		&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      "pod-a",
			},
		},
	)

	response, err := server.admitPod(
		context.Background(),
		request,
	)
	if err != nil {
		t.Fatal(err)
	}

	if !response.Allowed {
		t.Fatalf(
			"Pod was denied: %s",
			response.Result.Message,
		)
	}

	if len(response.Patch) != 0 {
		t.Fatalf(
			"default tenant Pod has unexpected patch: %s",
			response.Patch,
		)
	}
}

func TestAdmitPodUsesBoundNamespaceInsteadOfPodLabel(t *testing.T) {
	ctx := context.Background()
	server := newTestWebhookServer(readyTenant("tenant-a", 1))
	if _, err := server.kubernetesClientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "bound", Labels: map[string]string{
			tenantmeta.NamespaceManagedLabel: "true",
			tenantmeta.NamespaceTenantLabel:  "tenant-a",
		}},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := tenantPod("tenant-a")
	pod.Namespace = "bound"
	got, err := server.admitPod(ctx, podAdmissionRequest(t, pod))
	if err != nil || !got.Allowed || len(got.Patch) == 0 {
		t.Fatalf("expected scheduling patch for bound Namespace, got %+v, %v", got, err)
	}
	pod.Spec.HostNetwork = true
	got, err = server.admitPod(ctx, podAdmissionRequest(t, pod))
	if err != nil || got.Allowed {
		t.Fatalf("expected denial for host networking in bound Namespace, got %+v, %v", got, err)
	}
}

func TestAdmitPodRejectsWorkloadTenantMetadata(t *testing.T) {
	server := newTestWebhookServer(readyTenant("tenant-a", 1))
	for name, mutate := range map[string]func(*corev1.Pod){
		"legacy tenant label": func(pod *corev1.Pod) { pod.Labels = map[string]string{tenantmeta.PodTenantLabel: "tenant-a"} },
		"legacy io label":     func(pod *corev1.Pod) { pod.Labels = map[string]string{tenantmeta.LegacyTenantLabel: "tenant-a"} },
		"tenant annotation":   func(pod *corev1.Pod) { pod.Annotations = map[string]string{tenantmeta.PodTenantAnnotation: "tenant-a"} },
		"legacy io annotation": func(pod *corev1.Pod) {
			pod.Annotations = map[string]string{tenantmeta.LegacyTenantAnnotation: "tenant-a"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			pod := tenantPod("tenant-a")
			mutate(pod)
			response, err := server.admitPod(context.Background(), podAdmissionRequest(t, pod))
			if err != nil {
				t.Fatal(err)
			}
			if response.Allowed {
				t.Fatal("Pod-supplied tenant identity was trusted")
			}
		})
	}
}

func TestAdmitPodRejectsUnboundNamespace(t *testing.T) {
	server := newTestWebhookServer()
	ctx := context.Background()
	if _, err := server.kubernetesClientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "unbound"},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := tenantPod("tenant-a")
	pod.Namespace = "unbound"
	response, err := server.admitPod(ctx, podAdmissionRequest(t, pod))
	if err != nil {
		t.Fatal(err)
	}
	if response.Allowed {
		t.Fatal("Pod in an unbound Namespace was allowed")
	}
}

func TestAdmitPodRejectsUnknownTenant(
	t *testing.T,
) {
	server := newTestWebhookServer()

	request := podAdmissionRequest(
		t,
		tenantPod("tenant-a"),
	)

	response, err := server.admitPod(
		context.Background(),
		request,
	)
	if err != nil {
		t.Fatal(err)
	}

	if response.Allowed {
		t.Fatal("expected Pod denial")
	}

	if response.Result.Message != tenantNotFound {
		t.Fatalf(
			"got reason %q, want %q",
			response.Result.Message,
			tenantNotFound,
		)
	}
}

func TestAdmitPodRejectsTenantThatIsNotAssigned(
	t *testing.T,
) {
	tenant := readyTenant("tenant-a", 1)

	tenant.Status.Conditions[0].Status =
		metav1.ConditionFalse

	server := newTestWebhookServer(tenant)

	request := podAdmissionRequest(
		t,
		tenantPod("tenant-a"),
	)

	response, err := server.admitPod(
		context.Background(),
		request,
	)
	if err != nil {
		t.Fatal(err)
	}

	if response.Allowed {
		t.Fatal("expected Pod denial")
	}

	if response.Result.Message != tenantNotAssigned {
		t.Fatalf(
			"got reason %q, want %q",
			response.Result.Message,
			tenantNotAssigned,
		)
	}
}

func TestAdmitPodRejectsStaleTenantStatus(
	t *testing.T,
) {
	tenant := readyTenant("tenant-a", 2)

	tenant.Status.Conditions[0].
		ObservedGeneration = 1

	server := newTestWebhookServer(tenant)

	request := podAdmissionRequest(
		t,
		tenantPod("tenant-a"),
	)

	response, err := server.admitPod(
		context.Background(),
		request,
	)
	if err != nil {
		t.Fatal(err)
	}

	if response.Allowed {
		t.Fatal("expected Pod denial")
	}

	if response.Result.Message != tenantNotAssigned {
		t.Fatalf(
			"got reason %q, want %q",
			response.Result.Message,
			tenantNotAssigned,
		)
	}
}

func TestAdmitPodAddsTenantNodeSelector(
	t *testing.T,
) {
	server := newTestWebhookServer(
		readyTenant("tenant-a", 1),
	)

	pod := tenantPod("tenant-a")

	pod.Spec.NodeSelector = map[string]string{
		"kubernetes.io/arch": "amd64",
	}

	request := podAdmissionRequest(t, pod)

	response, err := server.admitPod(
		context.Background(),
		request,
	)
	if err != nil {
		t.Fatal(err)
	}

	if !response.Allowed {
		t.Fatalf(
			"Pod was denied: %s",
			response.Result.Message,
		)
	}

	if response.PatchType == nil ||
		*response.PatchType !=
			admissionv1.PatchTypeJSONPatch {
		t.Fatalf(
			"got patch type %v, want JSONPatch",
			response.PatchType,
		)
	}

	var patch []struct {
		Op    string            `json:"op"`
		Path  string            `json:"path"`
		Value map[string]string `json:"value"`
	}

	if err := json.Unmarshal(
		response.Patch,
		&patch,
	); err != nil {
		t.Fatalf(
			"decode patch: %v",
			err,
		)
	}

	if len(patch) != 1 {
		t.Fatalf(
			"got %d patch operations, want 1",
			len(patch),
		)
	}

	if patch[0].Op != "add" ||
		patch[0].Path != "/spec/nodeSelector" {
		t.Fatalf(
			"unexpected patch operation: %#v",
			patch[0],
		)
	}

	labelKey, err := tenantmeta.NodeTenantLabel(
		"tenant-a",
	)
	if err != nil {
		t.Fatal(err)
	}

	if patch[0].Value[labelKey] != "true" {
		t.Fatalf(
			"tenant selector = %q, want true",
			patch[0].Value[labelKey],
		)
	}

	if _, found := patch[0].Value[tenantmeta.NodePolicyReadyLabel]; found {
		t.Fatal("volatile readiness must not be a Pod selector")
	}
	if patch[0].Value["kubernetes.io/arch"] !=
		"amd64" {
		t.Fatal(
			"existing node selector was not preserved",
		)
	}
}

func TestAdmitPodRejectsNodeName(t *testing.T) {
	server := newTestWebhookServer(
		readyTenant("tenant-a", 1),
	)

	pod := tenantPod("tenant-a")
	pod.Spec.NodeName = "node-a"

	request := podAdmissionRequest(t, pod)

	response, err := server.admitPod(
		context.Background(),
		request,
	)
	if err != nil {
		t.Fatal(err)
	}

	if response.Allowed {
		t.Fatal("expected Pod denial")
	}

	if response.Result.Message !=
		podNodeNameNotAllowed {
		t.Fatalf(
			"got reason %q, want %q",
			response.Result.Message,
			podNodeNameNotAllowed,
		)
	}
}

func TestAdmitScheduledPodUpdate(t *testing.T) {
	label, err := tenantmeta.NodeTenantLabel("tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		node        string
		labeled     bool
		forged      bool
		wantAllowed bool
	}{
		{name: "assigned", node: "node-a", labeled: true, wantAllowed: true},
		{name: "missing node membership", node: "node-a"},
		{name: "stale node membership", node: "node-b", labeled: true},
		{name: "forged annotation", node: "node-a", labeled: true, forged: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestWebhookServer(readyTenant("tenant-a", 1))
			node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: tc.node}}
			if tc.labeled {
				node.Labels = map[string]string{label: "true"}
			}
			if _, err := server.kubernetesClientset.CoreV1().Nodes().Create(t.Context(), node, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			pod := tenantPod("tenant-a")
			pod.Spec.NodeName = node.Name
			if tc.forged {
				pod.Annotations = map[string]string{tenantmeta.LegacyTenantAnnotation: "tenant-b"}
			}
			request := podAdmissionRequest(t, pod)
			request.Operation = admissionv1.Update
			response, err := server.admitPod(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			if response.Allowed != tc.wantAllowed || response.PatchType != nil || len(response.Patch) != 0 {
				t.Fatalf("scheduled Pod UPDATE = %+v, want allowed=%t with no patch", response, tc.wantAllowed)
			}
		})
	}
}

func TestAdmitPodRejectsConflictingTenantSelector(
	t *testing.T,
) {
	server := newTestWebhookServer(
		readyTenant("tenant-a", 1),
	)

	pod := tenantPod("tenant-a")

	otherLabel, err := tenantmeta.NodeTenantLabel(
		"tenant-b",
	)
	if err != nil {
		t.Fatal(err)
	}

	pod.Spec.NodeSelector = map[string]string{
		otherLabel: "true",
	}

	request := podAdmissionRequest(t, pod)

	response, err := server.admitPod(
		context.Background(),
		request,
	)
	if err != nil {
		t.Fatal(err)
	}

	if response.Allowed {
		t.Fatal("expected Pod denial")
	}

	if response.Result.Message !=
		tenantNodeSelectorConflict {
		t.Fatalf(
			"got reason %q, want %q",
			response.Result.Message,
			tenantNodeSelectorConflict,
		)
	}
}

func TestAdmitPodRejectsVolatilePolicySelector(t *testing.T) {
	server := newTestWebhookServer(readyTenant("tenant-a", 1))
	for _, value := range []string{"true", "false"} {
		pod := tenantPod("tenant-a")
		pod.Spec.NodeSelector = map[string]string{tenantmeta.NodePolicyReadyLabel: value}
		resp, err := server.admitPod(t.Context(), podAdmissionRequest(t, pod))
		if err != nil || resp.Allowed || resp.Result.Message != tenantNodeSelectorConflict {
			t.Fatalf("reserved policy selector: %+v %v", resp, err)
		}
	}
}

func TestAdmitPodDoesNotPatchExistingTenantSelector(
	t *testing.T,
) {
	server := newTestWebhookServer(
		readyTenant("tenant-a", 1),
	)

	pod := tenantPod("tenant-a")

	labelKey, err := tenantmeta.NodeTenantLabel(
		"tenant-a",
	)
	if err != nil {
		t.Fatal(err)
	}

	pod.Spec.NodeSelector = map[string]string{
		labelKey: "true",
	}

	request := podAdmissionRequest(t, pod)

	response, err := server.admitPod(
		context.Background(),
		request,
	)
	if err != nil {
		t.Fatal(err)
	}

	if !response.Allowed {
		t.Fatalf(
			"Pod was denied: %s",
			response.Result.Message,
		)
	}

	if len(response.Patch) != 0 {
		t.Fatalf(
			"Pod has unexpected patch: %s",
			response.Patch,
		)
	}
}

func newTestWebhookServer(
	objects ...runtime.Object,
) *WebhookServer {
	workloads := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "tenant-a-ns",
		Labels: map[string]string{
			tenantmeta.NamespaceManagedLabel: "true",
			tenantmeta.NamespaceTenantLabel:  "tenant-a",
		},
	}}
	return NewWebhookServer(
		misokubefake.NewSimpleClientset(objects...),
		fake.NewClientset(workloads, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}),
		nil,
	)
}

func podAdmissionRequest(
	t *testing.T,
	pod *corev1.Pod,
) *admissionv1.AdmissionRequest {
	t.Helper()

	raw, err := json.Marshal(pod)
	if err != nil {
		t.Fatal(err)
	}

	return &admissionv1.AdmissionRequest{
		Namespace: pod.Namespace,
		Operation: admissionv1.Create,
		Object: runtime.RawExtension{
			Raw: raw,
		},
	}
}

func tenantPod(
	tenantName string,
) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: tenantName + "-ns",
			Name:      "pod-a",
		},
	}
}

func readyTenant(
	name string,
	generation int64,
) *misokubev1.Tenant {
	return &misokubev1.Tenant{
		ObjectMeta: metav1.ObjectMeta{
			Name:       name,
			Generation: generation,
		},
		Spec: misokubev1.TenantSpec{
			Zones: 1,
		},
		Status: misokubev1.TenantStatus{
			AssignedNodes: []string{
				"node-a",
			},
			Conditions: []metav1.Condition{
				{
					Type: tenantAssignedCondition,
					Status: metav1.
						ConditionTrue,
					ObservedGeneration: generation,
					Reason:             "Assigned",
				},
			},
		},
	}
}
