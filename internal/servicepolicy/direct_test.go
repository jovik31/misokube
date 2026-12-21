package servicepolicy

import (
	"net/netip"
	"reflect"
	"testing"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestDirectPodIdentitiesFilterAndRevoke(t *testing.T) {
	pod := func(name, namespace, node, ip string) *corev1.Pod {
		return &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, UID: types.UID(name)},
			Spec:       corev1.PodSpec{NodeName: node},
			Status:     corev1.PodStatus{PodIP: ip},
		}
	}
	ns := func(name string) *corev1.Namespace {
		return &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: name, Labels: map[string]string{tenantmeta.NamespaceManagedLabel: "true", tenantmeta.NamespaceTenantLabel: name},
		}}
	}
	local := pod("client", "blue", "node-1", "10.1.1.2")
	remote := pod("backend", "blue", "node-2", "10.1.2.2")
	unrelated := pod("other", "red", "node-3", "10.1.3.2")
	blue := ns("blue")
	red := ns("red")
	input := policyInputs{
		nodeName: "node-1", namespaces: []*corev1.Namespace{blue, red}, pods: []*corev1.Pod{local, remote, unrelated},
		tenants: []*misokubev1.Tenant{
			{ObjectMeta: metav1.ObjectMeta{Name: "blue"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "red"}},
		},
	}
	want := map[netip.Addr]string{
		netip.MustParseAddr("10.1.1.2"): "blue",
		netip.MustParseAddr("10.1.2.2"): "blue",
	}
	if got := directPodIdentities(input); !reflect.DeepEqual(got, want) {
		t.Fatalf("direct identities = %v, want %v", got, want)
	}
	terminating := metav1.Now()
	blue.DeletionTimestamp = &terminating
	if got := directPodIdentities(input); len(got) != 0 {
		t.Fatalf("terminating Namespace retained direct identities: %v", got)
	}
}
