package servicepolicy

import (
	"net/netip"
	"reflect"
	"testing"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

func TestCompileTenantServicePolicy(t *testing.T) {
	f := newPolicyFixture()
	want := []TenantPolicy{{
		Tenant:  "blue",
		Sources: []Source{{IP: netip.MustParseAddr("10.244.1.9"), IfIndex: 10}},
		Backends: []Backend{{
			VIP: netip.MustParseAddr("10.96.0.30"), Protocol: corev1.ProtocolUDP, Port: 90,
			IP: netip.MustParseAddr("10.244.2.7"), TargetPort: 9090,
		}},
	}}
	if got := f.compile(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Compile() = %+v, want %+v", got, want)
	}
}

func TestCompileRejectsUnverifiedServiceState(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*policyFixture)
	}{
		{"tenant deleted", func(f *policyFixture) { f.tenants[0].DeletionTimestamp = ptr.To(metav1.Now()) }},
		{"namespace unbound", func(f *policyFixture) { f.namespaces[0].Labels = nil }},
		{"stale source UID", func(f *policyFixture) { f.locals[0].UID = "old-source" }},
		{"source IP not owned", func(f *policyFixture) { f.locals[0].IP = netip.MustParseAddr("10.244.1.20") }},
		{"stale EndpointSlice owner", func(f *policyFixture) { f.service.UID = "new-service" }},
		{"manual EndpointSlice", func(f *policyFixture) { f.slice.Labels[discoveryv1.LabelManagedBy] = "manual" }},
		{"stale endpoint UID", func(f *policyFixture) { f.pods[2].UID = "new-backend" }},
		{"foreign endpoint", func(f *policyFixture) { f.pods[2].Namespace = "red" }},
		{"not ready", func(f *policyFixture) { f.slice.Endpoints[0].Conditions.Ready = ptr.To(false) }},
		{"wrong target port", func(f *policyFixture) { f.slice.Ports[0].Port = ptr.To(int32(9091)) }},
		{"external alias", func(f *policyFixture) { f.service.Spec.ExternalIPs = []string{"192.0.2.10"} }},
		{"host endpoint", func(f *policyFixture) { f.pods[2].Spec.HostNetwork = true }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newPolicyFixture()
			test.edit(&f)
			if got := f.compile(); len(got) != 0 {
				t.Fatalf("Compile() = %+v, want no grants", got)
			}
		})
	}
}

type policyFixture struct {
	tenants    []*misokubev1.Tenant
	namespaces []*corev1.Namespace
	service    *corev1.Service
	slice      *discoveryv1.EndpointSlice
	pods       []*corev1.Pod
	locals     []LocalPod
}

func (f policyFixture) compile() []TenantPolicy {
	return Compile(netip.MustParsePrefix("10.96.0.0/12"), f.tenants, f.namespaces,
		[]*corev1.Service{f.service}, []*discoveryv1.EndpointSlice{f.slice}, f.pods, f.locals)
}

func newPolicyFixture() policyFixture {
	return policyFixture{
		tenants: []*misokubev1.Tenant{
			{ObjectMeta: metav1.ObjectMeta{Name: "blue", UID: "blue"}},
			{ObjectMeta: metav1.ObjectMeta{Name: "red", UID: "red"}},
		},
		namespaces: []*corev1.Namespace{
			{ObjectMeta: metav1.ObjectMeta{Name: "blue-client", Labels: map[string]string{namespaceTenantLabel: "blue"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "blue-app", Labels: map[string]string{namespaceTenantLabel: "blue"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "red", Labels: map[string]string{namespaceTenantLabel: "red"}}},
		},
		service: &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{Namespace: "blue-app", Name: "echo", UID: "service"},
			Spec: corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, ClusterIP: "10.96.0.30",
				Selector: map[string]string{"app": "echo"}, Ports: []corev1.ServicePort{{
					Name: "echo", Protocol: corev1.ProtocolUDP, Port: 90, TargetPort: intstr.FromInt32(9090),
				}}},
		},
		slice: &discoveryv1.EndpointSlice{
			ObjectMeta: metav1.ObjectMeta{Namespace: "blue-app", Name: "echo-slice",
				Labels:          map[string]string{discoveryv1.LabelServiceName: "echo", discoveryv1.LabelManagedBy: "endpointslice-controller.k8s.io"},
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Service", Name: "echo", UID: "service", Controller: ptr.To(true)}}},
			AddressType: discoveryv1.AddressTypeIPv4,
			Ports:       []discoveryv1.EndpointPort{{Name: ptr.To("echo"), Protocol: ptr.To(corev1.ProtocolUDP), Port: ptr.To(int32(9090))}},
			Endpoints: []discoveryv1.Endpoint{{
				Addresses: []string{"10.244.2.7"}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)},
				TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: "blue-app", Name: "backend", UID: "backend"},
			}},
		},
		pods: []*corev1.Pod{
			{ObjectMeta: metav1.ObjectMeta{Namespace: "blue-client", Name: "a", UID: "source-a"}, Status: corev1.PodStatus{PodIP: "10.244.1.9"}},
			{ObjectMeta: metav1.ObjectMeta{Namespace: "red", Name: "b", UID: "source-b", Labels: map[string]string{namespaceTenantLabel: "blue"}},
				Status: corev1.PodStatus{PodIP: "10.244.1.10"}},
			{ObjectMeta: metav1.ObjectMeta{Namespace: "blue-app", Name: "backend", UID: "backend", Labels: map[string]string{"app": "echo"}},
				Status: corev1.PodStatus{PodIP: "10.244.2.7"}},
		},
		locals: []LocalPod{
			{IP: netip.MustParseAddr("10.244.1.9"), IfIndex: 10, UID: "source-a"},
			{IP: netip.MustParseAddr("10.244.1.10"), IfIndex: 11, UID: "source-b"},
		},
	}
}
