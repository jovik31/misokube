package servicepolicy

import (
	"net/netip"
	"reflect"
	"testing"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	"github/misokube/pkg/tenantmeta"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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
			IP: netip.MustParseAddr("10.244.2.7"), TargetPort: 9090, PodUID: "backend",
		}},
	}}
	if got := f.compile(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Compile() = %+v, want %+v", got, want)
	}
}

func TestRegisteredWorkloadLabelsCannotTransferAccess(t *testing.T) {
	f := newPolicyFixture()
	blue, red, backend := f.pods[0], f.pods[1], f.pods[2]
	// Each virtual cluster projects into one registered host Namespace.
	blue.Namespace = backend.Namespace
	f.namespaces = f.namespaces[1:]
	for _, ns := range f.namespaces {
		ns.Annotations = map[string]string{tenantmeta.VClusterAnnotation: ns.Labels[namespaceTenantLabel]}
	}
	blue.Spec.NodeName, red.Spec.NodeName, backend.Spec.NodeName = "local", "local", "remote"
	red.Labels = nil
	input := policyInputs{nodeName: "local", namespaces: f.namespaces, tenants: f.tenants, pods: f.pods}
	wantIDs := map[netip.Addr]string{
		f.locals[0].IP: "blue", f.locals[1].IP: "red", netip.MustParseAddr(backend.Status.PodIP): "blue",
	}
	wantSources := []Source{{IP: f.locals[0].IP, IfIndex: f.locals[0].IfIndex}}
	check := func(stage string) {
		t.Helper()
		if got := directPodIdentities(input); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("%s: direct identities = %v, want %v", stage, got, wantIDs)
		}
		got := f.compile()
		if len(got) != 1 || got[0].Tenant != "blue" || !reflect.DeepEqual(got[0].Sources, wantSources) ||
			len(got[0].Backends) != 1 || got[0].Backends[0].PodUID != backend.UID {
			t.Fatalf("%s: expected only the blue client and backend, got %+v", stage, got)
		}
	}
	check("initial ownership")
	red.Labels = map[string]string{tenantmeta.PodTenantLabel: "blue"}
	delete(wantIDs, f.locals[1].IP)
	check("foreign client claims blue")
	f.service.Labels = map[string]string{namespaceTenantLabel: "red"}
	check("blue Service claims red")
	blue.Labels = map[string]string{tenantmeta.PodTenantLabel: "red"}
	if got := f.compile(); len(got) != 0 {
		t.Fatalf("client with a Pod identity retained a grant: %+v", got)
	}
	blue.Labels = nil
	backend.Annotations = map[string]string{tenantmeta.LegacyTenantAnnotation: "blue"}
	if got := f.compile(); len(got) != 0 {
		t.Fatalf("backend with a Pod identity retained a grant: %+v", got)
	}
	if got := directPodIdentities(input); len(got) != 1 || got[f.locals[0].IP] != "blue" {
		t.Fatalf("only the unmodified blue client should have a direct identity: %v", got)
	}
}

func TestBindLocalBackendsUsesExactPodIdentity(t *testing.T) {
	f := newPolicyFixture()
	policies := f.compile()
	backend := &policies[0].Backends[0]
	old := LocalPod{IP: backend.IP, UID: backend.PodUID, IfIndex: 21, IfName: "veth-old"}
	bindLocalBackends(policies, []LocalPod{old})
	if backend.localIfIndex != old.IfIndex || backend.localIfName != old.IfName {
		t.Fatalf("backend missing verified local veth: %+v", backend)
	}
	newPod := LocalPod{IP: backend.IP, UID: "replacement", IfIndex: 25, IfName: "veth-new"}
	bindLocalBackends(policies, []LocalPod{newPod})
	if backend.localIfIndex != 0 || backend.localIfName != "" {
		t.Fatalf("old endpoint authorized a different Pod at the same IP: %+v", backend)
	}
}

func TestCompileRequiresRegisteredVClusterAPIOwners(t *testing.T) {
	f := newPolicyFixture()
	f.namespaces[1].Annotations = map[string]string{tenantmeta.VClusterAnnotation: "blue"}
	f.service.Name = "blue"
	f.service.Spec.Type = corev1.ServiceTypeNodePort
	f.service.Spec.Selector = map[string]string{"app": "vcluster", "release": "blue"}
	f.pods[2].Labels = f.service.Spec.Selector
	f.service.Spec.Ports = []corev1.ServicePort{
		{Name: "https", Protocol: corev1.ProtocolTCP, Port: 443, TargetPort: intstr.FromInt32(8443), NodePort: 31234},
		{Name: "kubelet", Protocol: corev1.ProtocolTCP, Port: 10250, TargetPort: intstr.FromInt32(8443), NodePort: 31235},
	}
	f.slice.Labels[discoveryv1.LabelServiceName] = "blue"
	f.slice.OwnerReferences[0].Name = "blue"
	f.slice.Ports = []discoveryv1.EndpointPort{
		{Name: ptr.To("https"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(int32(8443))},
		{Name: ptr.To("kubelet"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(int32(8443))},
	}

	pod := f.pods[2]
	pod.Name = "blue-template-pod"
	f.slice.Endpoints[0].TargetRef.Name = pod.Name
	pod.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "blue-template", UID: "rs", Controller: ptr.To(true),
	}}
	deployment := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
		Name: "blue", Namespace: pod.Namespace, UID: "deployment",
	}}
	replicaSet := &appsv1.ReplicaSet{ObjectMeta: metav1.ObjectMeta{
		Name: "blue-template", Namespace: pod.Namespace, UID: "rs",
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: "apps/v1", Kind: "Deployment", Name: "blue", UID: "deployment", Controller: ptr.To(true),
		}},
	}}
	compileAPI := func(input policyInputs) ([]TenantPolicy, string) {
		decisions := make(map[types.NamespacedName]serviceDecision)
		got := compile(netip.MustParsePrefix("10.96.0.0/12"), f.tenants, f.namespaces,
			[]*corev1.Service{f.service}, []*discoveryv1.EndpointSlice{f.slice}, f.pods, f.locals,
			indexVClusterWorkloads(input), decisions, nil)
		return got, decisions[types.NamespacedName{Namespace: f.service.Namespace, Name: f.service.Name}].reason
	}
	requireHTTPS := func(input policyInputs) {
		t.Helper()
		got, reason := compileAPI(input)
		if len(got) != 1 || got[0].Tenant != "blue" || len(got[0].Sources) != 1 ||
			len(got[0].Backends) != 1 || got[0].Backends[0].Port != 443 || got[0].Backends[0].TargetPort != 8443 ||
			!got[0].Backends[0].infrastructure {
			t.Fatalf("expected only the tenant API VIP and port, got %+v (%q)", got, reason)
		}
	}
	requireUnverified := func(input policyInputs) {
		t.Helper()
		got, reason := compileAPI(input)
		if len(got) != 0 || reason != "unverified_vcluster_api_backend" {
			t.Fatalf("expected no grant for an unverified API backend, got %+v (%q)", got, reason)
		}
	}
	legacy := policyInputs{deployments: []*appsv1.Deployment{deployment}, replicaSets: []*appsv1.ReplicaSet{replicaSet}}
	requireHTTPS(legacy)
	requireUnverified(policyInputs{})
	replicaSet.OwnerReferences[0].UID = "previous-deployment"
	requireUnverified(legacy)

	f.service.Spec.Type = corev1.ServiceTypeClusterIP
	for i := range f.service.Spec.Ports {
		f.service.Spec.Ports[i].NodePort = 0
	}
	pod.Name = "blue-0"
	f.slice.Endpoints[0].TargetRef.Name = pod.Name
	pod.OwnerReferences = []metav1.OwnerReference{{
		APIVersion: "apps/v1", Kind: "StatefulSet", Name: "blue", UID: "set", Controller: ptr.To(true),
	}}
	statefulSet := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{
		Name: "blue", Namespace: pod.Namespace, UID: "set",
	}}
	persistent := policyInputs{statefulSets: []*appsv1.StatefulSet{statefulSet}}
	requireHTTPS(persistent)
	// Keep the full controller chain, labels and VIP tuple. Without a
	// namespace registration this is an ordinary tenant Service.
	registration := f.namespaces[1].Annotations
	f.namespaces[1].Annotations = nil
	if got, _ := compileAPI(persistent); len(got) != 1 || len(got[0].Backends) != 2 ||
		got[0].Backends[0].infrastructure || got[0].Backends[1].infrastructure {
		t.Fatalf("unregistered ClusterIP inherited infrastructure status: %+v", got)
	}
	f.namespaces[1].Annotations = registration
	statefulSet.UID = "replacement"
	requireUnverified(persistent)
	statefulSet.UID = "set"
	pod.Labels = map[string]string{"app": "vcluster", "release": "blue", "vcluster.loft.sh/managed-by": "blue"}
	requireUnverified(persistent)

	f.service.Spec.Type = corev1.ServiceTypeNodePort
	f.namespaces[1].Annotations = nil
	if got, _ := compileAPI(persistent); len(got) != 0 {
		t.Fatalf("unregistered NodePort Service was granted access: %+v", got)
	}
}

func TestCompileRejectsUnverifiedServiceState(t *testing.T) {
	for _, test := range []struct {
		name string
		edit func(*policyFixture)
	}{
		{"tenant deleted", func(f *policyFixture) { f.tenants[0].DeletionTimestamp = ptr.To(metav1.Now()) }},
		{"namespace unbound", func(f *policyFixture) { f.namespaces[0].Labels = nil }},
		{"client Namespace registration disagrees with tenant", func(f *policyFixture) {
			f.namespaces[0].Annotations = map[string]string{tenantmeta.VClusterAnnotation: "red"}
		}},
		{"Service Namespace registration disagrees with tenant", func(f *policyFixture) {
			f.namespaces[1].Annotations = map[string]string{tenantmeta.VClusterAnnotation: "red"}
		}},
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

func TestCompileRejectsStaleControllerEndpointAfterPodIPReuse(t *testing.T) {
	f := newPolicyFixture()
	replacement := f.pods[2].DeepCopy()
	replacement.UID = "replacement"
	f.pods[2] = replacement
	name := f.service.Namespace + "/" + f.service.Name
	freshCompile := func() ([]TenantPolicy, string) {
		decisions := make(map[types.NamespacedName]serviceDecision)
		policies := compile(netip.MustParsePrefix("10.96.0.0/12"), f.tenants, f.namespaces,
			[]*corev1.Service{f.service}, []*discoveryv1.EndpointSlice{f.slice}, f.pods, f.locals, vclusterWorkloads{}, decisions, nil)
		key := types.NamespacedName{Namespace: f.service.Namespace, Name: f.service.Name}
		return policies, decisions[key].reason
	}
	if got, reason := freshCompile(); len(got) != 0 || reason != "unverified_endpoint_pod" {
		t.Fatalf("%s stale controller EndpointSlice: policies = %+v, reason = %q", name, got, reason)
	}
	f.slice.Endpoints[0].TargetRef.UID = replacement.UID
	if got, reason := freshCompile(); len(got) != 1 || reason != "" {
		t.Fatalf("%s refreshed controller EndpointSlice: policies = %+v, reason = %q", name, got, reason)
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
			{ObjectMeta: metav1.ObjectMeta{Name: "blue-client", Labels: map[string]string{tenantmeta.NamespaceManagedLabel: "true", namespaceTenantLabel: "blue"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "blue-app", Labels: map[string]string{tenantmeta.NamespaceManagedLabel: "true", namespaceTenantLabel: "blue"}}},
			{ObjectMeta: metav1.ObjectMeta{Name: "red", Labels: map[string]string{tenantmeta.NamespaceManagedLabel: "true", namespaceTenantLabel: "red"}}},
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
			{ObjectMeta: metav1.ObjectMeta{Namespace: "red", Name: "b", UID: "source-b"},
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
