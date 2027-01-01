package servicepolicy

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"testing"

	"github/misokube/pkg/ebpf/loader"
	filestore "github/misokube/pkg/store/file"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

func proxyGuard(t *testing.T) (*Guard, *loader.ServiceSnapshot) {
	t.Helper()
	state, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	g, err := NewBPFGuard(netip.MustParsePrefix("10.96.0.0/12"), netip.MustParsePrefix("10.244.0.0/16"), netip.MustParseAddr("172.18.0.3"),
		netip.MustParseAddr("10.244.1.1"), state)
	if err != nil {
		t.Fatal(err)
	}
	if g.nft != nil || g.selectBackends == nil || g.checkSelectors == nil {
		t.Fatal("expected a native guard without any nftables dependency")
	}
	current := &loader.ServiceSnapshot{}
	g.selectBackends = func(snapshot loader.ServiceSnapshot, _ uint64) error {
		*current = snapshot
		return nil
	}
	g.checkSelectors = func(uint64) error { return nil }
	return g, current
}

func frontendsForPath(snapshot *loader.ServiceSnapshot, path uint8) []loader.ServiceFrontend {
	var out []loader.ServiceFrontend
	for _, frontend := range snapshot.Frontends {
		if frontend.Path == path {
			out = append(out, frontend)
		}
	}
	return out
}

func TestNewBPFGuardValidatesConfiguration(t *testing.T) {
	g, _ := proxyGuard(t)
	for _, invalid := range []struct {
		cidr         netip.Prefix
		nodeIP, vtep netip.Addr
		generations  generationStorage
	}{
		{netip.Prefix{}, g.nodeIP, g.vtep, g.generations},
		{netip.MustParsePrefix("fd00::/64"), g.nodeIP, g.vtep, g.generations},
		{g.serviceCIDR, netip.Addr{}, g.vtep, g.generations},
		{g.serviceCIDR, g.nodeIP, netip.MustParseAddr("127.0.0.1"), g.generations},
		{g.serviceCIDR, g.serviceCIDR.Addr(), g.vtep, g.generations},
		{g.serviceCIDR, g.nodeIP, g.serviceCIDR.Addr(), g.generations},
		{g.serviceCIDR, g.nodeIP, g.vtep, nil},
	} {
		if _, err := NewBPFGuard(invalid.cidr, g.clusterPodCIDR, invalid.nodeIP, invalid.vtep, invalid.generations); err == nil {
			t.Fatalf("accepted invalid native configuration: %+v", invalid)
		}
	}
	if loader.NativeServiceLease != policyLease {
		t.Fatal("native Service lease and Pod IP reuse timing disagree")
	}
}

func TestProxyPublishesOnlyVerifiedGroups(t *testing.T) {
	g, current := proxyGuard(t)
	f := newDNSFixture()
	input := policyInputs{tenants: f.tenants, namespaces: f.namespaces, pods: f.pods,
		services: []*corev1.Service{f.service, f.dns, f.api}, slices: []*discoveryv1.EndpointSlice{f.slice, f.dnsSlice, f.apiSlice}}
	w, err := newWatcher(klog.Background(), g.serviceCIDR, func(context.Context) (policyInputs, error) { return input, nil },
		nil, func() []LocalPod { return f.locals }, g, func([]netip.Addr) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	w.proxy = true
	apply := func() {
		t.Helper()
		if err := w.reconcile(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	apply()
	pods := func() []loader.ServiceFrontend { return frontendsForPath(current, loader.ServicePod) }
	if len(pods()) != 4 || len(current.Members) != 5 || len(frontendsForPath(current, loader.ServiceHost)) != 3 {
		t.Fatalf("unexpected selection snapshot %+v", current)
	}
	for _, fnt := range pods() {
		// Native clients can use DNS, only the blue client can reach echo,
		// and only a verified CoreDNS Pod can use the host API.
		vip := fnt.VIP.String()
		if fnt.Infrastructure != (vip == f.dns.Spec.ClusterIP || vip == f.api.Spec.ClusterIP) {
			t.Fatalf("wrong infrastructure classification: %+v", fnt)
		}
		if fnt.Count != 1 || len(fnt.Targets) != 1 || fnt.Generation != 1 || fnt.Group == 0 {
			t.Fatalf("unexpected slots for %v", fnt)
		}
		for i, local := range f.locals {
			member := loader.ServiceMember{IP: local.IP, IfIndex: uint32(local.IfIndex), Group: fnt.Group}
			want := (vip == f.dns.Spec.ClusterIP && i < 3) || (vip == f.service.Spec.ClusterIP && i == 0) || (vip == f.api.Spec.ClusterIP && i == 2)
			if slices.Contains(current.Members, member) != want {
				t.Fatalf("source %v grant to %s should be %t", local.IP, vip, want)
			}
		}
	}
	wantSources := []loader.ServiceSource{
		{IP: f.locals[0].IP, IfIndex: 10, Tenant: "blue", Legacy: true},
		{IP: f.locals[1].IP, IfIndex: 11, Tenant: "red", Legacy: true},
		{IP: f.locals[2].IP, IfIndex: 12, Legacy: true},
	}
	for i := range wantSources {
		wantSources[i].Generation = uint32(affinityID(string(f.locals[i].UID)))
	}
	if current.PodCIDR != g.clusterPodCIDR {
		t.Fatalf("masquerade Pod CIDR %s, expected %s", current.PodCIDR, g.clusterPodCIDR)
	}
	wantVIPs := []loader.ServiceVIP{
		{IP: netip.MustParseAddr(f.api.Spec.ClusterIP)}, {IP: netip.MustParseAddr(f.dns.Spec.ClusterIP)},
		{IP: netip.MustParseAddr(f.service.Spec.ClusterIP), Tenant: "blue"},
	}
	if !slices.Equal(current.Sources, wantSources) || !slices.Equal(current.VIPs, wantVIPs) {
		t.Fatalf("unexpected sources or VIP attribution: %+v", current)
	}
	if slot := pods()[0].Targets[0]; slot != (loader.ServiceTarget{IP: netip.MustParseAddr("10.244.2.7"), Port: 9090, IfIndex: loader.RemotePodIfIndex}) {
		t.Fatalf("bad slot: %v", slot)
	}

	name := types.NamespacedName{Namespace: f.service.Namespace, Name: f.service.Name}
	f.service.Spec.InternalTrafficPolicy = ptr.To(corev1.ServiceInternalTrafficPolicyLocal)
	// Force the intermediate publication without DNS grants. It must use
	// the same filtered tenant policies as the final publication.
	input.slices = []*discoveryv1.EndpointSlice{f.slice, f.apiSlice}
	apply()
	if len(pods()) != 0 {
		t.Fatal("Local or DNS backend survived intermediate withdrawal")
	}
	input.slices = append(input.slices, f.dnsSlice)
	apply()
	if len(pods()) != 3 || w.decisions[name].reason != "no_local_backends" {
		t.Fatal("Local selected remote backend")
	}
	f.locals = append(f.locals, LocalPod{UID: "backend", IP: netip.MustParseAddr("10.244.2.7"), IfIndex: 18, IfName: "local"})
	apply()
	if len(pods()) != 4 || w.decisions[name].reason != "granted" || pods()[0].Targets[0].IfIndex != 18 {
		t.Fatal("verified Local backend missing its CNI binding")
	}
	f.service.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
	apply()
	if len(pods()) != 4 || w.decisions[name].reason != "granted" ||
		pods()[0].AffinityTimeoutSeconds != uint32(corev1.DefaultClientIPServiceAffinitySeconds) {
		t.Fatal("verified local backend missing default ClientIP affinity")
	}
	f.service.Spec.SessionAffinityConfig = &corev1.SessionAffinityConfig{ClientIP: &corev1.ClientIPConfig{}}
	for _, seconds := range []int32{1, 86400, 0, -1, 86401} {
		f.service.Spec.SessionAffinityConfig.ClientIP.TimeoutSeconds = &seconds
		apply()
		if seconds > 0 && seconds <= 86400 {
			if len(pods()) != 4 || pods()[0].AffinityTimeoutSeconds != uint32(seconds) {
				t.Fatalf("timeout %d was not applied", seconds)
			}
		} else if len(pods()) != 3 || w.decisions[name].reason != "unsupported_session_affinity" {
			t.Fatalf("invalid timeout %d did not withhold the Service", seconds)
		}
	}

	g.checkSelectors = func(uint64) error { return errors.New("lost pin") }
	if err := w.reconcile(t.Context()); err == nil || !w.fenced || w.AttachmentEpoch() != 0 {
		t.Fatal("worker remained eligible after losing selector map")
	}
	if current.Frontends == nil || len(current.Frontends) != 0 || len(current.Members) != 0 ||
		len(current.Sources)+len(current.VIPs)+len(current.Nodes) != 0 ||
		current.CIDR != g.serviceCIDR || current.NodeIP != g.nodeIP || current.VTEP != g.vtep {
		t.Fatal("fence did not publish an active, empty selection snapshot")
	}
}

func TestTenantServiceCannotClaimInfrastructureByTupleOrName(t *testing.T) {
	g, current := proxyGuard(t)
	shared := newDNSFixture()
	for _, service := range []*corev1.Service{shared.dns, shared.api} {
		f := newPolicyFixture()
		f.service.Name, f.service.Spec.ClusterIP = service.Name, service.Spec.ClusterIP
		f.slice.Labels[discoveryv1.LabelServiceName], f.slice.OwnerReferences[0].Name = service.Name, service.Name
		port := service.Spec.Ports[0]
		f.service.Spec.Ports[0] = port
		f.slice.Ports[0] = discoveryv1.EndpointPort{Name: &port.Name, Protocol: &port.Protocol, Port: &port.TargetPort.IntVal}
		input := policyInputs{tenants: f.tenants, namespaces: f.namespaces, pods: f.pods,
			services: []*corev1.Service{f.service}, slices: []*discoveryv1.EndpointSlice{f.slice}}
		w, err := newWatcher(klog.Background(), g.serviceCIDR, nil, nil, func() []LocalPod { return f.locals }, g, func([]netip.Addr) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		w.proxy = true
		if err := w.apply(t.Context(), input, testLeaseDeadline(t)); err != nil {
			t.Fatal(err)
		}
		if len(current.Frontends) != 1 || current.Frontends[0].Path != loader.ServicePod ||
			current.Frontends[0].Infrastructure || len(current.Members) != 1 || current.Members[0].IP != f.locals[0].IP {
			t.Fatalf("expected ordinary blue grant for %s: %+v", service.Name, current)
		}
	}
}

func TestProxyAffinityTracksAllocationAndBackendIdentity(t *testing.T) {
	g, current := proxyGuard(t)
	f := newPolicyFixture()
	f.service.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
	address := &networkingv1.IPAddress{ObjectMeta: metav1.ObjectMeta{Name: f.service.Spec.ClusterIP, UID: "address"},
		Spec: networkingv1.IPAddressSpec{ParentRef: &networkingv1.ParentReference{Resource: "services", Namespace: f.service.Namespace, Name: f.service.Name}}}
	input := policyInputs{tenants: f.tenants, namespaces: f.namespaces, pods: f.pods,
		services: []*corev1.Service{f.service}, slices: []*discoveryv1.EndpointSlice{f.slice}, addresses: []*networkingv1.IPAddress{address}}
	w, err := newWatcher(klog.Background(), g.serviceCIDR, nil, nil, func() []LocalPod { return f.locals }, g, func([]netip.Addr) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	w.proxy = true
	apply := func(count int) loader.ServiceFrontend {
		t.Helper()
		if err := w.apply(t.Context(), input, testLeaseDeadline(t)); err != nil {
			t.Fatal(err)
		}
		if len(current.Frontends) != 1 || len(current.Members) != 1 || current.Members[0].IP != f.locals[0].IP {
			t.Fatalf("unexpected affinity grants: %+v", current)
		}
		frontend := current.Frontends[0]
		if frontend.AffinityID == 0 || frontend.Count != uint16(count) || len(frontend.Targets) != count || len(frontend.BackendIDs) != count ||
			slices.Contains(frontend.BackendIDs, 0) {
			t.Fatalf("invalid affinity metadata: %+v", frontend)
		}
		return frontend
	}
	original := apply(1)
	// Add a backend before the original slot, then remove it again. The
	// surviving backend identity must follow the NAT tuple to slot two.
	pod := f.pods[2].DeepCopy()
	pod.Name, pod.UID, pod.Status.PodIP = "other", "other", "10.244.2.6"
	ep := f.slice.Endpoints[0].DeepCopy()
	ep.Addresses[0], ep.TargetRef.Name, ep.TargetRef.UID = pod.Status.PodIP, pod.Name, pod.UID
	input.pods = append(input.pods, pod)
	f.slice.Endpoints = append(f.slice.Endpoints, *ep)
	moved := apply(2)
	if moved.Targets[1] != original.Targets[0] || moved.Generation != original.Generation || moved.AffinityID != original.AffinityID ||
		moved.BackendIDs[1] != original.BackendIDs[0] || moved.BackendIDs[0] == moved.BackendIDs[1] {
		t.Fatalf("backend identity did not follow its slot: %+v -> %+v", original, moved)
	}
	f.slice.Endpoints = f.slice.Endpoints[:1]
	if got := apply(1); got.AffinityID != original.AffinityID || !slices.Equal(got.BackendIDs, original.BackendIDs) {
		t.Fatal("surviving affinity identity changed after backend removal")
	}
	f.pods[2].UID = "replacement"
	f.slice.Endpoints[0].TargetRef.UID = "replacement"
	replaced := apply(1)
	if replaced.Generation != original.Generation+1 || replaced.BackendIDs[0] == original.BackendIDs[0] {
		t.Fatal("replacement Pod inherited a binding to the same IP")
	}
	f.service.Spec.Ports[0].TargetPort = intstr.FromInt32(9080)
	f.slice.Ports[0].Port = ptr.To(int32(9080))
	retargeted := apply(1)
	if retargeted.BackendIDs[0] == replaced.BackendIDs[0] {
		t.Fatal("new target port inherited old binding")
	}
	f.service.UID, f.slice.OwnerReferences[0].UID = "new-service", "new-service"
	recreated := apply(1)
	if recreated.Generation != retargeted.Generation+1 || recreated.AffinityID == retargeted.AffinityID {
		t.Fatal("recreated Service inherited old affinity")
	}
	address.UID = "new-address"
	reallocated := apply(1)
	if reallocated.Generation != recreated.Generation+1 || reallocated.AffinityID == recreated.AffinityID {
		t.Fatal("reallocated VIP inherited old affinity")
	}
	f.tenants[0].UID = "new-tenant"
	if got := apply(1); got.AffinityID == reallocated.AffinityID {
		t.Fatal("recreated tenant inherited old affinity")
	}
	f.service.Spec.SessionAffinity = corev1.ServiceAffinityNone
	if err := w.apply(t.Context(), input, testLeaseDeadline(t)); err != nil {
		t.Fatal(err)
	}
	if len(current.Frontends) != 1 || current.Frontends[0].AffinityID != 0 ||
		current.Frontends[0].AffinityTimeoutSeconds != 0 || current.Frontends[0].BackendIDs != nil {
		t.Fatalf("affinity metadata survived disabling ClientIP: %+v", current)
	}
}

func TestProxyClientIPExcludesInfrastructureAndNodePorts(t *testing.T) {
	g, current := proxyGuard(t)
	host := hostProxyFixture()
	host.services, host.slices = host.services[1:], host.slices[1:] // only kube-dns and kubernetes
	for _, input := range []policyInputs{host, nodePortFixture()} {
		// Supply a verified client for each Service, including the registered
		// vCluster API and the CoreDNS bootstrap grant.
		var local []LocalPod
		for i, pod := range input.pods {
			local = append(local, LocalPod{IP: netip.MustParseAddr(pod.Status.PodIP), UID: pod.UID, IfIndex: 10 + i})
		}
		w, err := newWatcher(klog.Background(), g.serviceCIDR, nil, nil, func() []LocalPod { return local }, g, func([]netip.Addr) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		w.proxy = true
		if err := w.apply(t.Context(), input, testLeaseDeadline(t)); err != nil {
			t.Fatal(err)
		}
		if len(w.last.host) == 0 || len(frontendsForPath(current, loader.ServicePod)) == 0 {
			t.Fatal("fixture missing expected host and managed frontends")
		}
		for _, f := range current.Frontends {
			if f.Infrastructure != (f.Path == loader.ServicePod) {
				t.Fatalf("only the Pod-facing DNS and API grants should carry infrastructure status: %+v", f)
			}
		}
		for _, service := range input.services {
			service.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
		}
		if err := w.apply(t.Context(), input, testLeaseDeadline(t)); err != nil {
			t.Fatal(err)
		}
		if len(w.last.host) != 0 || len(current.Frontends) != 0 {
			t.Fatalf("published unsupported infrastructure or NodePort affinity: %+v, %+v", w.last.host, current.Frontends)
		}
	}
}

func TestProxyBackendSlotsAndIsolation(t *testing.T) {
	g, current := proxyGuard(t)
	f := newPolicyFixture()
	policies := f.compile()
	backends := policies[0].Backends
	backends[0].allocation = allocationIdentity{ServiceUID: f.service.UID}
	other := backends[0]
	other.IP, other.PodUID = netip.MustParseAddr("10.244.2.8"), "second"
	tcp := other
	tcp.Protocol = corev1.ProtocolTCP
	policies[0].Backends = append(backends, tcp, other)
	policy := Policy{Services: policies, Sources: policies[0].Sources}
	if _, err := g.Replace(t.Context(), policy, testLeaseDeadline(t)); err != nil {
		t.Fatal(err)
	}
	if len(current.Frontends) != 2 || current.Frontends[0].Protocol != unix.IPPROTO_UDP || current.Frontends[0].Count != 2 ||
		current.Frontends[1].Protocol != unix.IPPROTO_TCP || current.Frontends[1].Count != 1 {
		t.Fatalf("bad frontend counts: %+v", current)
	}
	if !slices.Equal(current.Frontends[0].Targets, []loader.ServiceTarget{
		{IP: backends[0].IP, Port: backends[0].TargetPort, IfIndex: loader.RemotePodIfIndex},
		{IP: other.IP, Port: other.TargetPort, IfIndex: loader.RemotePodIfIndex},
	}) || !slices.Equal(current.Frontends[1].Targets, []loader.ServiceTarget{{IP: tcp.IP, Port: tcp.TargetPort, IfIndex: loader.RemotePodIfIndex}}) {
		t.Fatalf("incorrect transport-specific target order: %+v", current.Frontends)
	}
	// A frontend must never mix quota classifications or source groups.
	policy.Services[0].Backends[2].infrastructure = true
	if _, err := g.Replace(t.Context(), policy, testLeaseDeadline(t)); err == nil {
		t.Fatal("accepted conflicting infrastructure status within a frontend")
	}
	policy.Services[0].Backends[2].infrastructure = false
	policy.Services = append(policy.Services, policies[0])
	if _, err := g.Replace(t.Context(), policy, testLeaseDeadline(t)); err == nil {
		t.Fatal("accepted conflicting frontend ownership")
	}
}

func TestPodNodePortDeniedBeforeMasquerade(t *testing.T) {
	g, current := proxyGuard(t)
	input := nodePortFixture()
	policy := Policy{host: compileHostProxy(g.serviceCIDR, input), nodeIPs: []netip.Addr{input.nodeIP, netip.MustParseAddr("192.0.2.33")}}
	if _, err := g.Replace(t.Context(), policy, testLeaseDeadline(t)); err != nil {
		t.Fatal(err)
	}
	frontends := frontendsForPath(current, loader.ServiceNodePort)
	if !slices.Equal(current.Nodes, policy.nodeIPs) || len(frontends) != 1 || frontends[0].VIP != input.nodeIP ||
		frontends[0].Port != 31443 || frontends[0].Protocol != unix.IPPROTO_TCP || len(current.Members) != 0 {
		t.Fatalf("missing node or NodePort denial inputs: %+v", current)
	}
}

func TestProxyEgressRequiresExactSource(t *testing.T) {
	g, current := proxyGuard(t)
	source := Source{IP: netip.MustParseAddr("10.244.1.5"), IfIndex: 12, IfName: "syncer"}
	other := Source{IP: source.IP, IfIndex: 33, IfName: "stale"}
	api := netip.MustParseAddrPort("192.0.2.10:6443")
	policy := Policy{Sources: []Source{source}, LegacyEgress: []Source{other}, HostAPI: []HostAPIClient{
		{Source: source, Destination: api},
		{Source: other, Destination: netip.MustParseAddrPort("192.0.2.11:6443")},
	}}
	if _, err := g.Replace(t.Context(), policy, testLeaseDeadline(t)); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(current.Sources, []loader.ServiceSource{{IP: source.IP, IfIndex: 12, API: api}}) {
		t.Fatalf("stale attachment changed the egress grant: %+v", current.Sources)
	}
}
