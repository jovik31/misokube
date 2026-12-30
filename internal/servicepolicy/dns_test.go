package servicepolicy

import (
	"net/netip"
	"reflect"
	"testing"

	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
)

func TestCompileDNSSeparatesSharedDNSFromAPIBootstrap(t *testing.T) {
	f := newDNSFixture()
	got := f.compileDNS()
	want := DNSPolicy{
		Backends: []netip.Addr{netip.MustParseAddr("10.244.0.10"), netip.MustParseAddr("10.244.1.8")},
		Policies: []TenantPolicy{
			{Tenant: "kube-system/kube-dns", Sources: []Source{
				{IfIndex: 10, IP: netip.MustParseAddr("10.244.1.9")},
				{IfIndex: 11, IP: netip.MustParseAddr("10.244.1.10")},
				{IfIndex: 12, IP: netip.MustParseAddr("10.244.1.8")},
			}, Backends: []Backend{
				{VIP: netip.MustParseAddr("10.96.0.10"), Protocol: corev1.ProtocolTCP, Port: 53,
					IP: netip.MustParseAddr("10.244.0.10"), TargetPort: 53, PodUID: "dns-remote", infrastructure: true},
				{VIP: netip.MustParseAddr("10.96.0.10"), Protocol: corev1.ProtocolUDP, Port: 53,
					IP: netip.MustParseAddr("10.244.0.10"), TargetPort: 53, PodUID: "dns-remote", infrastructure: true},
			}},
			{Tenant: "kube-system/coredns-to-apiserver",
				Sources: []Source{{IfIndex: 12, IP: netip.MustParseAddr("10.244.1.8")}},
				Backends: []Backend{{VIP: netip.MustParseAddr("10.96.0.1"), Protocol: corev1.ProtocolTCP, Port: 443,
					IP: netip.MustParseAddr("172.18.0.7"), TargetPort: 6443, infrastructure: true}}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CompileDNS() = %+v, want %+v", got, want)
	}

	f.dnsSlice.Endpoints[0].Conditions.Ready = ptr.To(false)
	got = f.compileDNS()
	if !reflect.DeepEqual(got.Backends, want.Backends) || !reflect.DeepEqual(got.Policies, want.Policies[1:]) {
		t.Fatalf("CompileDNS() before CoreDNS readiness = %+v, want API bootstrap and protected identities", got)
	}
}

func TestCompileDNSRejectsUnverifiedInfrastructure(t *testing.T) {
	for _, test := range []struct {
		name    string
		edit    func(*dnsFixture)
		wantDNS bool
	}{
		{"unexpected DNS selector", func(f *dnsFixture) { f.dns.Spec.Selector = map[string]string{"app": "other"} }, false},
		{"stale DNS owner", func(f *dnsFixture) { f.dnsSlice.OwnerReferences[0].UID = "old" }, false},
		{"foreign DNS Pod", func(f *dnsFixture) { f.dnsSlice.Endpoints[0].TargetRef.Namespace = "red" }, false},
		{"unverified DNS service account", func(f *dnsFixture) { f.dnsPods[0].Spec.ServiceAccountName = "default" }, false},
		{"mismatched API slice", func(f *dnsFixture) { f.apiSlice.Name = "unrelated" }, true},
		{"unexpected API endpoint port", func(f *dnsFixture) { f.apiSlice.Ports[0].Port = ptr.To(int32(8080)) }, true},
		{"API endpoint points to a Pod IP", func(f *dnsFixture) { f.apiSlice.Endpoints[0].Addresses = []string{"10.244.2.7"} }, true},
		{"API endpoint is Pod-targeted", func(f *dnsFixture) { f.apiSlice.Endpoints[0].TargetRef = &corev1.ObjectReference{Kind: "Pod"} }, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newDNSFixture()
			test.edit(&f)
			got := f.compileDNS()
			if test.wantDNS {
				if len(got.Policies) != 1 || got.Policies[0].Tenant != "kube-system/kube-dns" || len(got.Backends) != 2 {
					t.Fatalf("CompileDNS() = %+v, want shared DNS only", got)
				}
			} else if len(got.Policies) != 0 || len(got.Backends) != 0 {
				t.Fatalf("CompileDNS() = %+v, want no DNS identities or grants", got)
			}
		})
	}
}

func TestVClusterHostDNSRequiresNamespaceOptIn(t *testing.T) {
	f := newDNSFixture()
	f.namespaces[0].Annotations = map[string]string{tenantmeta.VClusterAnnotation: "blue"}
	source := Source{IfIndex: f.locals[0].IfIndex, IP: f.locals[0].IP}
	hasSource := func(dns DNSPolicy) bool {
		for _, grant := range dns.Policies {
			if grant.Tenant == "kube-system/kube-dns" {
				for _, client := range grant.Sources {
					if client == source {
						return true
					}
				}
			}
		}
		return false
	}
	if hasSource(f.compileDNS()) {
		t.Fatal("vCluster workload received shared DNS without opt-in")
	}
	f.namespaces[0].Annotations[tenantmeta.AllowHostDNSAnnotation] = "true"
	if !hasSource(f.compileDNS()) {
		t.Fatal("administrator opt-in did not enable shared DNS")
	}
	delete(f.namespaces[0].Labels, namespaceTenantLabel)
	if hasSource(f.compileDNS()) {
		t.Fatal("a vCluster with a missing tenant binding fell back to legacy DNS")
	}
}

type dnsFixture struct {
	policyFixture
	dns, api           *corev1.Service
	dnsSlice, apiSlice *discoveryv1.EndpointSlice
	dnsPods            []*corev1.Pod
}

func (f dnsFixture) compileDNS() DNSPolicy {
	return CompileDNS(netip.MustParsePrefix("10.96.0.0/16"), f.tenants, f.namespaces,
		[]*corev1.Service{f.service, f.dns, f.api}, []*discoveryv1.EndpointSlice{f.slice, f.dnsSlice, f.apiSlice}, f.pods, f.locals)
}

func newDNSFixture() dnsFixture {
	f := dnsFixture{policyFixture: newPolicyFixture()}
	for _, namespace := range []string{tenantmeta.CoreDNSNamespace, apiNamespace, "unbound", "invalid"} {
		f.namespaces = append(f.namespaces, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
	}
	f.namespaces[len(f.namespaces)-1].Labels = map[string]string{namespaceTenantLabel: "missing-tenant"}
	dnsSelector := map[string]string{tenantmeta.CoreDNSPodLabel: tenantmeta.CoreDNSServiceName}
	f.dns = &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: tenantmeta.CoreDNSServiceName, Namespace: tenantmeta.CoreDNSNamespace, UID: "dns-service"},
		Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.10", Selector: dnsSelector, Ports: []corev1.ServicePort{
			{Name: "dns", Port: 53, TargetPort: intstr.FromInt32(53), Protocol: corev1.ProtocolUDP},
			{Name: "dns-tcp", Port: 53, TargetPort: intstr.FromInt32(53), Protocol: corev1.ProtocolTCP},
			{Name: "metrics", Port: 9153, TargetPort: intstr.FromInt32(9153), Protocol: corev1.ProtocolTCP},
		}},
	}
	f.dnsSlice = &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Name: "dns-slice", Namespace: f.dns.Namespace,
			Labels: map[string]string{discoveryv1.LabelServiceName: f.dns.Name, discoveryv1.LabelManagedBy: "endpointslice-controller.k8s.io"},
			OwnerReferences: []metav1.OwnerReference{
				{APIVersion: "v1", Kind: "Service", Name: f.dns.Name, UID: f.dns.UID, Controller: ptr.To(true)},
			}},
		AddressType: discoveryv1.AddressTypeIPv4,
	}
	for _, port := range f.dns.Spec.Ports {
		f.dnsSlice.Ports = append(f.dnsSlice.Ports, discoveryv1.EndpointPort{
			Name: ptr.To(port.Name), Port: ptr.To(port.TargetPort.IntVal), Protocol: ptr.To(port.Protocol),
		})
	}
	for _, fixture := range []struct {
		pod, ip                   string
		namespace, serviceAccount string
		ifIndex                   int
	}{
		{"dns-remote", "10.244.0.10", f.dns.Namespace, coreDNSServiceAccount, 0},
		{"dns-local", "10.244.1.8", f.dns.Namespace, coreDNSServiceAccount, 12},
		{"unbound-client", "10.244.1.7", "unbound", "default", 13},
		{"invalid-client", "10.244.1.6", "invalid", "default", 14},
	} {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: fixture.pod, Namespace: fixture.namespace, UID: types.UID(fixture.pod)},
			Spec:       corev1.PodSpec{ServiceAccountName: fixture.serviceAccount},
			Status:     corev1.PodStatus{PodIP: fixture.ip},
		}
		f.pods = append(f.pods, pod)
		if fixture.ifIndex != 0 {
			f.locals = append(f.locals, LocalPod{IP: netip.MustParseAddr(fixture.ip), IfIndex: fixture.ifIndex, UID: pod.UID})
		}
		if pod.Namespace == f.dns.Namespace {
			pod.Labels = dnsSelector
			f.dnsPods = append(f.dnsPods, pod)
			f.dnsSlice.Endpoints = append(f.dnsSlice.Endpoints, discoveryv1.Endpoint{
				Addresses: []string{fixture.ip}, Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(fixture.ifIndex == 0)},
				TargetRef: &corev1.ObjectReference{Kind: "Pod", Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID},
			})
		}
	}
	f.api = &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: apiService, Namespace: apiNamespace, UID: "kubernetes-service",
			Labels: map[string]string{"provider": "kubernetes", "component": "apiserver"}},
		Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.1", Ports: []corev1.ServicePort{
			{Name: "https", Port: 443, TargetPort: intstr.FromInt32(6443), Protocol: corev1.ProtocolTCP},
		}},
	}
	f.apiSlice = &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{Name: apiService, Namespace: apiNamespace,
			Labels: map[string]string{discoveryv1.LabelServiceName: apiService}},
		AddressType: discoveryv1.AddressTypeIPv4,
		Ports:       []discoveryv1.EndpointPort{{Name: ptr.To("https"), Port: ptr.To(int32(6443)), Protocol: ptr.To(corev1.ProtocolTCP)}},
		Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"172.18.0.7"},
			Conditions: discoveryv1.EndpointConditions{Ready: ptr.To(true)}}},
	}
	return f
}
