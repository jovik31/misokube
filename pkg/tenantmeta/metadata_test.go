package tenantmeta

import (
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTenantForPodUsesOnlyTrustedNamespaceBinding(t *testing.T) {
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "tenant-namespace",
		Labels: map[string]string{
			NamespaceManagedLabel: "true",
			NamespaceTenantLabel:  "tenant-a",
		},
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: namespace.Name}}
	if got, err := TenantForPod(pod, namespace); err != nil || got != "tenant-a" {
		t.Fatalf("TenantForPod() = %q, %v; want tenant-a", got, err)
	}

	for name, mutate := range map[string]func(*corev1.Pod){
		"forged label":      func(pod *corev1.Pod) { pod.Labels = map[string]string{PodTenantLabel: "tenant-b"} },
		"legacy label":      func(pod *corev1.Pod) { pod.Labels = map[string]string{LegacyTenantLabel: "tenant-b"} },
		"forged annotation": func(pod *corev1.Pod) { pod.Annotations = map[string]string{PodTenantAnnotation: "tenant-b"} },
		"legacy annotation": func(pod *corev1.Pod) { pod.Annotations = map[string]string{LegacyTenantAnnotation: "tenant-b"} },
	} {
		t.Run(name, func(t *testing.T) {
			forged := pod.DeepCopy()
			mutate(forged)
			if got, err := TenantForPod(forged, namespace); err == nil || got != "" {
				t.Fatalf("TenantForPod() = %q, %v; want forged identity rejected", got, err)
			}
		})
	}
}

func TestBoundTenantRequiresManagedBindingExceptInfrastructure(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		labels    map[string]string
		want      string
		wantError bool
	}{
		{name: "unbound workload namespace", wantError: true},
		{name: "tenant label without managed marker", labels: map[string]string{NamespaceTenantLabel: "tenant-a"}, wantError: true},
		{name: "managed without tenant", labels: map[string]string{NamespaceManagedLabel: "true"}, wantError: true},
		{name: "reserved system tenant", labels: map[string]string{NamespaceManagedLabel: "true", NamespaceTenantLabel: "system"}, wantError: true},
		{name: "infrastructure name with workload binding", namespace: "default", labels: map[string]string{NamespaceManagedLabel: "true", NamespaceTenantLabel: "blue"}, wantError: true},
		{name: "unmanaged storage addon", namespace: "local-path-storage", wantError: true},
		{name: "default is explicit infrastructure allowlist", namespace: "default", want: DefaultTenant},
		{name: "kube-system is explicit infrastructure allowlist", namespace: "kube-system", want: DefaultTenant},
		{name: "enrolled tenant", labels: map[string]string{NamespaceManagedLabel: "true", NamespaceTenantLabel: "tenant-a"}, want: "tenant-a"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			namespaceName := tt.namespace
			if namespaceName == "" {
				namespaceName = "tenant-namespace"
			}
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespaceName, Labels: tt.labels}}
			got, err := BoundTenant(namespace)
			if (err != nil) != tt.wantError || got != tt.want {
				t.Fatalf("BoundTenant() = %q, %v; want %q, error=%v", got, err, tt.want, tt.wantError)
			}
		})
	}
}

func TestRegisteredNamespaceRequiresConsistentTenantBinding(t *testing.T) {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "app", Labels: map[string]string{NamespaceManagedLabel: "true"},
		Annotations: map[string]string{VClusterAnnotation: "registered"},
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: ns.Name}}
	for _, claimed := range []string{"", "other", DefaultTenant} {
		ns.Labels[NamespaceTenantLabel] = claimed
		if got, err := TenantForPod(pod, ns); err == nil || got != "" || RegisteredVCluster(ns) != "" {
			t.Fatalf("mismatched registration accepted for %q: %q, %v", claimed, got, err)
		}
	}
	ns.Labels[NamespaceTenantLabel] = "registered"
	if got := RegisteredVCluster(ns); got != "registered" {
		t.Fatalf("valid registration rejected: %q", got)
	}
	pod.Namespace = "different"
	if _, err := TenantForPod(pod, ns); err == nil {
		t.Fatal("Pod from a different Namespace accepted")
	}
}

func TestPodsInDifferentNamespacesCanShareOneTrustedTenant(t *testing.T) {
	for _, name := range []string{"app-a", "app-b"} {
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				NamespaceManagedLabel: "true",
				NamespaceTenantLabel:  "tenant-blue",
			},
		}}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: name}}
		if got, err := TenantForPod(pod, namespace); err != nil || got != "tenant-blue" {
			t.Fatalf("Namespace %q resolved to %q, %v; want tenant-blue", name, got, err)
		}
	}
}

func TestNodeTenantLabel(t *testing.T) {
	got, err := NodeTenantLabel("tenant-a")
	if err != nil {
		t.Fatal(err)
	}

	if want := "misokube.com/tenant.tenant-a"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestNamespaceBindingFitsNodeLabel(t *testing.T) {
	for _, tt := range []struct {
		name  string
		valid bool
	}{
		{strings.Repeat("x", 56), true},
		{strings.Repeat("x", 57), false},
		{"app.team", true},
		{" app.team ", false},
		{"Uppercase", false},
		{"app..team", false},
		{"", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := NodeTenantLabel(tt.name)
			if (err == nil) != tt.valid {
				t.Fatalf("NodeTenantLabel(%q) error = %v", tt.name, err)
			}
			ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name: "workloads", Labels: map[string]string{
					NamespaceManagedLabel: "true", NamespaceTenantLabel: tt.name,
				},
			}}
			if got, err := BoundTenant(ns); (err == nil) != tt.valid || (tt.valid && got != tt.name) {
				t.Fatalf("BoundTenant() = %q, %v", got, err)
			}
		})
	}
}

func TestTenants(t *testing.T) {
	labels := map[string]string{
		"misokube.com/tenant.beta":  "true",
		"misokube.com/tenant.alpha": "true",
		"misokube.com/tenant.skip":  "false",
		"example.com/other":         "true",
	}

	got := Tenants(labels)
	want := []string{"alpha", "beta"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestVTEPMetadataRoundTrip(t *testing.T) {
	want := VTEP{
		IP:  netip.MustParseAddr("10.0.0.8"),
		MAC: mustMAC(t, "02:42:ac:11:00:08"),
	}

	labels, annotations, err := VTEPNodeMetadata(want)
	if err != nil {
		t.Fatal(err)
	}

	got, ready, err := VTEPFromMetadata(labels, annotations)
	if err != nil {
		t.Fatal(err)
	}
	if !ready {
		t.Fatal("expected VTEP to be ready")
	}
	if got.IP != want.IP || got.MAC.String() != want.MAC.String() {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestVTEPFromMetadataNotReady(t *testing.T) {
	_, ready, err := VTEPFromMetadata(nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ready {
		t.Fatal("expected VTEP not ready")
	}
}

func mustMAC(t *testing.T, value string) net.HardwareAddr {
	t.Helper()
	mac, err := net.ParseMAC(value)
	if err != nil {
		t.Fatal(err)
	}
	return mac
}
