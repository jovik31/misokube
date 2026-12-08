package tenantmeta

import (
	"net"
	"net/netip"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestRegisteredNamespaceRequiresConsistentTenantBinding(t *testing.T) {
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: "tenant-namespace", Labels: map[string]string{PodTenantLabel: "other"},
	}}
	for _, test := range []struct {
		name   string
		labels map[string]string
	}{
		{name: "missing"},
		{name: "different live tenant", labels: map[string]string{NamespaceTenantLabel: "other"}},
		{name: "default identity", labels: map[string]string{NamespaceTenantLabel: DefaultTenant}},
	} {
		t.Run(test.name, func(t *testing.T) {
			namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name: pod.Namespace, Labels: test.labels, Annotations: map[string]string{VClusterAnnotation: "registered"},
			}}
			if tenant, err := TenantForPod(pod, namespace); err == nil || tenant != "" {
				t.Fatalf("got tenant %q, err %v; want an invalid registration error", tenant, err)
			}
		})
	}
}

func TestResolvePodTenant(t *testing.T) {
	tests := []struct {
		name      string
		namespace string
		labels    map[string]string
		want      string
	}{
		{
			name:      "explicit tenant",
			namespace: "application",
			labels: map[string]string{
				PodTenantLabel: "tenant-a",
			},
			want: "tenant-a",
		},
		{
			name:      "unlabeled pod uses default tenant",
			namespace: "application",
			labels:    nil,
			want:      DefaultTenant,
		},
		{
			name:      "empty tenant label uses default tenant",
			namespace: "application",
			labels: map[string]string{
				PodTenantLabel: "",
			},
			want: DefaultTenant,
		},
		{
			name:      "kube-system pod uses default tenant",
			namespace: "kube-system",
			labels:    nil,
			want:      DefaultTenant,
		},
		{
			name:      "kube-system overrides explicit tenant label",
			namespace: "kube-system",
			labels: map[string]string{
				PodTenantLabel: "tenant-a",
			},
			want: DefaultTenant,
		},
		{
			name:      "tenant label is trimmed",
			namespace: "application",
			labels: map[string]string{
				PodTenantLabel: "  tenant-a  ",
			},
			want: "tenant-a",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ResolvePodTenant(tt.namespace, tt.labels)
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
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

func TestNodeTenantLabelRejectsInvalidName(t *testing.T) {
	if _, err := NodeTenantLabel(""); err == nil {
		t.Fatal("expected error for empty tenant name")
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
