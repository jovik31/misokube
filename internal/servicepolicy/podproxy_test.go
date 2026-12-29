package servicepolicy

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github/misokube/pkg/ebpf/loader"
	filestore "github/misokube/pkg/store/file"
	"golang.org/x/sys/unix"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/knftables"
)

func proxyGuard(t *testing.T) (*Guard, *knftables.Fake, *serviceSelectors) {
	t.Helper()
	state, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	nft := knftables.NewFake(knftables.IPv4Family, guardTable)
	g := &Guard{nft: nft, serviceCIDR: netip.MustParsePrefix("10.96.0.0/12"), podInterfaceGroup: 42, vxlanInterface: "vxlan0", generations: state}
	current := &serviceSelectors{}
	g.selectBackends = func(frontends []loader.ServiceFrontend, members []loader.ServiceMember) error {
		*current = serviceSelectors{frontends: frontends, members: members}
		return nil
	}
	g.checkSelectors = func() error { return nil }
	return g, nft, current
}

func TestProxyPublishesOnlyVerifiedGroups(t *testing.T) {
	g, nft, current := proxyGuard(t)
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
	if len(current.frontends) != 4 || len(current.members) != 5 {
		t.Fatalf("unexpected selection snapshot %+v", current)
	}
	for _, fnt := range current.frontends {
		// Native clients can use DNS, only the blue client can reach echo,
		// and only a verified CoreDNS Pod can use the host API.
		vip := fnt.VIP.String()
		if fnt.Count != 1 {
			t.Fatalf("unexpected slots for %v", fnt)
		}
		for i, local := range f.locals {
			member := loader.ServiceMember{IP: local.IP, IfIndex: uint32(local.IfIndex), Group: fnt.Group}
			want := (vip == f.dns.Spec.ClusterIP && i < 3) || (vip == f.service.Spec.ClusterIP && i == 0) || (vip == f.api.Spec.ClusterIP && i == 2)
			if slices.Contains(current.members, member) != want {
				t.Fatalf("source %v grant to %s should be %t", local.IP, vip, want)
			}
		}
	}
	slot := nft.Table.Maps[serviceSlots].FindElement("10.96.0.30", "udp", "90", "0x10000")
	if slot == nil || !slices.Equal(slot.Value, []string{"10.244.2.7", "9090"}) {
		t.Fatalf("bad slot: %v", slot)
	}
	if len(nft.Table.Maps[hostDNAT+"_targets"].Elements) != 3 {
		t.Fatal("missing host DNS or API routes")
	}

	name := types.NamespacedName{Namespace: f.service.Namespace, Name: f.service.Name}
	f.service.Spec.InternalTrafficPolicy = ptr.To(corev1.ServiceInternalTrafficPolicyLocal)
	// Force the intermediate publication without DNS grants. It must use
	// the same filtered tenant policies as the final publication.
	input.slices = []*discoveryv1.EndpointSlice{f.slice, f.apiSlice}
	apply()
	if len(current.frontends) != 0 {
		t.Fatal("Local or DNS backend survived intermediate withdrawal")
	}
	input.slices = append(input.slices, f.dnsSlice)
	apply()
	if len(current.frontends) != 3 || w.decisions[name].reason != "no_local_backends" {
		t.Fatal("Local selected remote backend")
	}
	f.locals = append(f.locals, LocalPod{UID: "backend", IP: netip.MustParseAddr("10.244.2.7"), IfIndex: 18, IfName: "local"})
	apply()
	if len(current.frontends) != 4 || w.decisions[name].reason != "granted" {
		t.Fatal("verified Local backend missing")
	}
	f.service.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
	apply()
	if len(current.frontends) != 3 || w.decisions[name].reason != "unsupported_session_affinity" {
		t.Fatal("ignored affinity requirement")
	}

	g.checkSelectors = func() error { return errors.New("lost pin") }
	if err := w.reconcile(t.Context()); err == nil || !w.fenced || w.AttachmentEpoch() != 0 {
		t.Fatal("worker remained eligible after losing selector map")
	}
	if current.frontends == nil || len(current.frontends) != 0 || len(current.members) != 0 || len(nft.Table.Maps[serviceSlots].Elements) != 0 ||
		len(nft.Table.Maps[hostDNAT+"_targets"].Elements) != 0 {
		t.Fatal("fence did not publish an active, empty selection snapshot")
	}
}

func TestProxyBackendSlotsAndIsolation(t *testing.T) {
	g, nft, current := proxyGuard(t)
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
	if _, err := g.Replace(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
	if len(current.frontends) != 2 || current.frontends[0].Protocol != unix.IPPROTO_UDP || current.frontends[0].Count != 2 ||
		current.frontends[1].Protocol != unix.IPPROTO_TCP || current.frontends[1].Count != 1 {
		t.Fatalf("bad frontend counts: %+v", current)
	}
	if row := nft.Table.Maps[serviceSlots].FindElement("10.96.0.30", "udp", "90", "0x20000"); row == nil || row.Value[0] != other.IP.String() {
		t.Fatal("missing second backend")
	}
	for _, want := range []string{"type nat hook prerouting priority -100", "meta mark set meta mark & 0xf000ffff", "(meta mark & 0xfff0000) map @service_slots", "ct original ip daddr @tenant_service_vips iif . ip saddr vmap @source_tenant_checks"} {
		if !strings.Contains(nft.Dump(), want) {
			t.Fatalf("missing proxy rule %q", want)
		}
	}
	// A frontend must never combine the backends of independent groups.
	policy.Services = append(policy.Services, policies[0])
	if _, err := g.Replace(t.Context(), policy); err == nil {
		t.Fatal("accepted conflicting frontend ownership")
	}
	policy.Services = policies
	g.selectBackends = nil
	if _, err := g.Replace(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
	if nft.Table.Chains[podDNAT] != nil || nft.Table.Chains[hostDNAT] != nil || nft.Table.Maps[serviceSlots] != nil {
		t.Fatal("kube-proxy mode retained translation hooks")
	}
}

func TestPodNodePortDeniedBeforeMasquerade(t *testing.T) {
	g, nft, _ := proxyGuard(t)
	input := nodePortFixture()
	policy := Policy{host: compileHostProxy(g.serviceCIDR, input), nodeIPs: []netip.Addr{input.nodeIP, netip.MustParseAddr("192.0.2.33")}}
	if _, err := g.Replace(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
	if nft.Table.Sets["proxy_nodes"].FindElement("192.0.2.33") == nil || nft.Table.Sets["external_ports"].FindElement("31443") == nil ||
		!strings.Contains(nft.Table.Chains[guardAuthorize].Rules[1].Rule, "ip daddr @proxy_nodes tcp dport @external_ports counter drop") {
		t.Fatal("managed Pod can use another node's API NodePort via general egress")
	}
}
