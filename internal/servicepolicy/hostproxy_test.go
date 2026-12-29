package servicepolicy

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"

	filestore "github/misokube/pkg/store/file"
	"github/misokube/pkg/tenantmeta"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/knftables"
)

var hostProxyCIDR = netip.MustParsePrefix("10.96.0.0/16")

func hostProxyFixture() policyInputs {
	f := newDNSFixture()
	return policyInputs{
		nodeIP: netip.MustParseAddr("172.18.0.3"), tenants: f.tenants, namespaces: f.namespaces, pods: f.pods,
		services: []*corev1.Service{f.service, f.dns, f.api}, slices: []*discoveryv1.EndpointSlice{f.slice, f.dnsSlice, f.apiSlice},
	}
}

func TestHostServicesAreScopedToInfrastructure(t *testing.T) {
	input := hostProxyFixture()
	policy := compileHostProxy(hostProxyCIDR, input)
	if len(policy) != 3 {
		t.Fatalf("expected the API and both DNS transports only, got %+v", policy)
	}
	for _, test := range []struct {
		address  string
		protocol corev1.Protocol
		target   string
	}{
		{"10.96.0.1:443", corev1.ProtocolTCP, "172.18.0.7:6443"},
		{"10.96.0.10:53", corev1.ProtocolTCP, "10.244.0.10:53"},
		{"10.96.0.10:53", corev1.ProtocolUDP, "10.244.0.10:53"},
	} {
		rows := policy[hostFrontend{address: netip.MustParseAddrPort(test.address), protocol: test.protocol}]
		if len(rows) != 1 || netip.AddrPortFrom(rows[0].IP, rows[0].TargetPort).String() != test.target {
			t.Fatalf("unexpected %s listener for %s: %+v", test.protocol, test.address, rows)
		}
	}
	input.slices[1].OwnerReferences[0].UID = "wrong"
	input.slices[2].Endpoints[0].Addresses[0] = input.pods[0].Status.PodIP
	if policy := compileHostProxy(hostProxyCIDR, input); len(policy) != 0 {
		t.Fatalf("unverified infrastructure retained grants: %+v", policy)
	}
}

func TestHostNetworkPlatformServices(t *testing.T) {
	for _, test := range []struct {
		namespace, service, account, selector, app string
		port, target                               int32
	}{
		{"default", "misokube-webhook", "orchestrator-service-account", "app", "orchestrator", 443, 8443},
		{"misokube-system", "tenant-api", "tenant-api", "app", "tenant-api", 8080, 8080},
		{"kube-system", "metrics-server", "metrics-server", "k8s-app", "metrics-server", 443, 4443},
	} {
		t.Run(test.service, func(t *testing.T) {
			f := newPolicyFixture()
			svc, slice, pod := f.service, f.slice, f.pods[2]
			svc.Name, svc.Namespace = test.service, test.namespace
			svc.Spec.Selector = map[string]string{test.selector: test.app}
			svc.Spec.Ports = []corev1.ServicePort{{Name: "https", Port: test.port, Protocol: corev1.ProtocolTCP, TargetPort: intstr.FromString("web")}}
			slice.Namespace, slice.OwnerReferences[0].Name, slice.Labels[discoveryv1.LabelServiceName] = test.namespace, svc.Name, svc.Name
			slice.Ports = []discoveryv1.EndpointPort{{Name: ptr.To("https"), Protocol: ptr.To(corev1.ProtocolTCP), Port: &test.target}}
			slice.Endpoints[0].TargetRef.Namespace = test.namespace
			slice.Endpoints[0].Addresses[0] = "172.18.0.2"
			pod.Namespace, pod.Labels = test.namespace, svc.Spec.Selector
			pod.Spec.HostNetwork, pod.Spec.ServiceAccountName = true, test.account
			pod.Spec.Containers = []corev1.Container{{Ports: []corev1.ContainerPort{{Name: "web", ContainerPort: test.target}}}}
			pod.Status = corev1.PodStatus{PodIP: "172.18.0.2", HostIP: "172.18.0.2", Phase: corev1.PodRunning}
			other := pod.DeepCopy()
			other.UID = "unrelated-host-pod"
			input := policyInputs{services: []*corev1.Service{svc}, namespaces: []*corev1.Namespace{{ObjectMeta: metav1.ObjectMeta{Name: test.namespace}}},
				slices: []*discoveryv1.EndpointSlice{slice}, pods: []*corev1.Pod{pod, other}}
			if got := compileHostProxy(hostProxyCIDR, input); len(got) != 1 {
				t.Fatalf("missed valid host Pod sharing an address: %+v", got)
			}
			for _, mutate := range []func(*corev1.Pod){
				func(p *corev1.Pod) { p.Spec.ServiceAccountName = "other" },
				func(p *corev1.Pod) { p.Status.HostIP = "172.18.0.3" },
				func(p *corev1.Pod) { p.Spec.HostNetwork = false },
				func(p *corev1.Pod) { p.Spec.Containers[0].Ports[0].ContainerPort++ },
				func(p *corev1.Pod) { p.Labels = nil },
			} {
				input.pods[0] = pod.DeepCopy()
				mutate(input.pods[0])
				if got := compileHostProxy(hostProxyCIDR, input); len(got) != 0 {
					t.Fatalf("published invalid host backend: %+v", got)
				}
			}
		})
	}
}

func nodePortFixture() policyInputs {
	f := newPolicyFixture()
	svc, slice, pod := f.service, f.slice, f.pods[2]
	f.namespaces[1].Annotations = map[string]string{tenantmeta.VClusterAnnotation: "blue"}
	svc.Name, svc.Spec.Type = "blue", corev1.ServiceTypeNodePort
	svc.Spec.Selector = map[string]string{"app": "vcluster", "release": "blue"}
	slice.Labels[discoveryv1.LabelServiceName], slice.OwnerReferences[0].Name = "blue", "blue"
	svc.Spec.Ports, slice.Ports = nil, nil
	for _, port := range []corev1.ServicePort{
		{Name: "https", Protocol: corev1.ProtocolTCP, Port: 443, TargetPort: intstr.FromInt32(8443), NodePort: 31443},
		{Name: "kubelet", Protocol: corev1.ProtocolTCP, Port: 10250, TargetPort: intstr.FromInt32(8443), NodePort: 31444},
	} {
		svc.Spec.Ports = append(svc.Spec.Ports, port)
		slice.Ports = append(slice.Ports, discoveryv1.EndpointPort{Name: &port.Name, Protocol: &port.Protocol, Port: &port.TargetPort.IntVal})
	}
	pod.Name, pod.Labels = "blue-0", svc.Spec.Selector
	slice.Endpoints[0].TargetRef.Name = pod.Name
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "StatefulSet", Name: "blue", UID: "set", Controller: ptr.To(true)}}
	set := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Namespace: pod.Namespace, Name: "blue", UID: "set"}}
	pod.Spec.ServiceAccountName = "vc-blue"
	set.Spec.Template.Spec.ServiceAccountName = "vc-blue"
	address := &networkingv1.IPAddress{ObjectMeta: metav1.ObjectMeta{Name: svc.Spec.ClusterIP, UID: "allocation"},
		Spec: networkingv1.IPAddressSpec{ParentRef: &networkingv1.ParentReference{Resource: "services", Namespace: svc.Namespace, Name: svc.Name}}}
	return policyInputs{nodeIP: netip.MustParseAddr("172.18.0.3"), tenants: f.tenants, namespaces: f.namespaces,
		services: []*corev1.Service{svc}, slices: []*discoveryv1.EndpointSlice{slice}, pods: []*corev1.Pod{pod},
		statefulSets: []*appsv1.StatefulSet{set}, addresses: []*networkingv1.IPAddress{address}}
}

func TestOnlyRegisteredHTTPSNodePort(t *testing.T) {
	frontend := hostFrontend{address: netip.MustParseAddrPort("172.18.0.3:31443"), protocol: corev1.ProtocolTCP, external: true}
	input := nodePortFixture()
	policy := compileHostProxy(hostProxyCIDR, input)
	if len(policy) != 1 || len(policy[frontend]) != 1 || policy[frontend][0].allocation.AddressUID != "allocation" {
		t.Fatalf("expected only the verified HTTPS NodePort: %+v", policy)
	}
	for name, edit := range map[string]func(*policyInputs){
		"missing node IP":          func(i *policyInputs) { i.nodeIP = netip.Addr{} },
		"wrong namespace":          func(i *policyInputs) { i.namespaces[1].Annotations = nil },
		"unverified control plane": func(i *policyInputs) { i.statefulSets[0].UID = "stale" },
		"wrong service account": func(i *policyInputs) {
			i.pods[0].Spec.ServiceAccountName = "other"
			i.statefulSets[0].Spec.Template.Spec.ServiceAccountName = "other"
		},
		"wrong target": func(i *policyInputs) {
			i.services[0].Spec.Ports[0].TargetPort = intstr.FromInt32(9443)
			i.slices[0].Ports[0].Port = ptr.To(int32(9443))
		},
		"withdrawn tenant":   func(i *policyInputs) { i.tenants = nil },
		"missing tenant UID": func(i *policyInputs) { i.tenants[0].UID = "" },
		"foreign address":    func(i *policyInputs) { i.addresses[0].Spec.ParentRef.Namespace = "foreign" },
		"duplicate port":     func(i *policyInputs) { i.services[0].Spec.Ports[1].NodePort = 31443 },
		"stale endpoint":     func(i *policyInputs) { i.pods[0].UID = "new" },
		"endpoint targets VIP": func(i *policyInputs) {
			i.pods[0].Status.PodIP = "10.96.0.1"
			i.slices[0].Endpoints[0].Addresses[0] = i.pods[0].Status.PodIP
		},
		"local only": func(i *policyInputs) {
			i.services[0].Spec.ExternalTrafficPolicy = corev1.ServiceExternalTrafficPolicyLocal
		},
		"bad slice":        func(i *policyInputs) { i.slices[0].Labels[discoveryv1.LabelManagedBy] = "other" },
		"unready endpoint": func(i *policyInputs) { i.slices[0].Endpoints[0].Conditions.Ready = ptr.To(false) },
	} {
		t.Run(name, func(t *testing.T) {
			input := nodePortFixture()
			edit(&input)
			if got := compileHostProxy(hostProxyCIDR, input); len(got) != 0 {
				t.Fatalf("retained invalid NodePort: %+v", got)
			}
		})
	}
}

func TestHostProxyNATLeaseAndRevocation(t *testing.T) {
	state, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	nft := knftables.NewFake(knftables.IPv4Family, guardTable)
	g := &Guard{nft: nft, serviceCIDR: hostProxyCIDR, podInterfaceGroup: 42, vxlanInterface: "vxlan0", generations: state}
	replace := func(host hostProxyPolicy) {
		t.Helper()
		tx := nft.NewTransaction()
		tx.Add(&knftables.Table{})
		tx.Delete(&knftables.Table{})
		tx.Add(&knftables.Table{})
		if err := g.addHostProxy(t.Context(), tx, host); err != nil {
			t.Fatal(err)
		}
		if err := nft.Run(t.Context(), tx); err != nil {
			t.Fatal(err)
		}
	}
	input := nodePortFixture()
	publish := func(generation int) {
		t.Helper()
		policy := compileHostProxy(hostProxyCIDR, input)
		host := hostProxyFixture()
		host.slices[1].Endpoints[1].Conditions.Ready = ptr.To(true)
		for k, v := range compileHostProxy(hostProxyCIDR, host) {
			policy[k] = v
		}
		replace(policy)
		mark := nodePortMark | uint32(generation)<<generationShift
		check := fmt.Sprintf("host_mark_%x", mark)
		grant := nft.Table.Maps[hostGrants].FindElement("172.18.0.3", "tcp", "31443", "10.244.2.7", "8443")
		if len(nft.Table.Maps[hostDNAT+"_targets"].Elements) != 3 || len(nft.Table.Maps[nodePortDNAT+"_targets"].Elements) != 1 ||
			grant == nil || len(grant.Value) != 1 || grant.Value[0] != "goto "+check {
			t.Fatalf("wrong frontend or generation: %s", nft.Dump())
		}
		rules := nft.Table.Chains[check].Rules
		if len(rules) != 2 || rules[0].Rule != fmt.Sprintf("ct mark & %#x == %#x counter return", proxyMarkMask, mark) ||
			rules[1].Rule != "counter drop" {
			t.Fatalf("mark check did not require exact match: %s", nft.Dump())
		}
	}
	publish(1)
	for _, rule := range []string{
		"meta iifgroup 42 return", "iifname \"vxlan0\" return", "masquerade", "dnat to 10.244.2.7:8443",
		"numgen random mod 2 == 0", "meta l4proto @fresh_host_proxy", "ct reply proto-src vmap @host_proxy_grants", "verify_host_proxy counter drop",
	} {
		if !strings.Contains(nft.Dump(), rule) {
			t.Fatalf("missing %q: %s", rule, nft.Dump())
		}
	}
	tx := nft.NewTransaction()
	renewHostProxy(tx)
	if err := nft.Run(t.Context(), tx); err != nil {
		t.Fatal(err)
	}
	if len(nft.Table.Sets[hostLease].Elements) != 2 || *nft.Table.Sets[hostLease].Timeout != policyLease {
		t.Fatal("proxy lease renewal failed")
	}
	replace(nil)
	if len(nft.Table.Maps[hostGrants].Elements) != 0 || len(nft.Table.Maps[nodePortDNAT+"_targets"].Elements) != 0 ||
		!strings.Contains(nft.Dump(), "jump verify_host_proxy") {
		t.Fatalf("withdrawal still permits tracked traffic: %s", nft.Dump())
	}
	input.addresses[0].UID = "renewed"
	publish(2)
	input.pods[0].UID = "replacement"
	input.slices[0].Endpoints[0].TargetRef.UID = "replacement"
	publish(3)
}
