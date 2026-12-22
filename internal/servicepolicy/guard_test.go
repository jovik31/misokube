package servicepolicy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github/misokube/pkg/store"
	filestore "github/misokube/pkg/store/file"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/knftables"
)

func TestDirectAuthorizationIndependentOfServiceGrants(t *testing.T) {
	state, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	nft := knftables.NewFake(knftables.IPv4Family, guardTable)
	g := &Guard{nft: nft, serviceCIDR: netip.MustParsePrefix("10.96.0.0/16"), podInterfaceGroup: 42,
		vxlanInterface: "misokube-vxlan0", generations: state}
	var policy Policy
	for i := 1; i <= 128; i++ {
		src := Source{IP: netip.AddrFrom4([4]byte{10, 244, 0, byte(i)}), IfIndex: 10 + i, IfName: fmt.Sprintf("veth%d", i)}
		policy.Sources = append(policy.Sources, src)
		policy.Services = append(policy.Services, TenantPolicy{Sources: []Source{src}, Backends: []Backend{{
			VIP: netip.AddrFrom4([4]byte{10, 96, 0, byte(i)}), IP: src.IP, Protocol: corev1.ProtocolTCP,
			Port: 80, TargetPort: 8080, allocation: allocationIdentity{ServiceUID: types.UID("service-" + src.IfName)},
		}}})
	}
	policy.LegacyEgress = policy.Sources
	var direct []string
	for _, n := range []int{0, 1, 128, 0} {
		snapshot := policy
		snapshot.Services = policy.Services[:n]
		if _, err := g.Replace(t.Context(), snapshot); err != nil {
			t.Fatal(err)
		}
		var rules []string
		for _, rule := range nft.Table.Chains[guardAuthorize].Rules {
			rules = append(rules, rule.Rule)
		}
		if direct == nil {
			direct = rules
			// A translated request cannot fall through to direct or legacy egress.
			if len(rules) < 6 || rules[0] != "ip saddr != @fresh_sources goto drop_source_lease" ||
				rules[1] != "ct direction reply return" || rules[2] != "ct direction original ct status dnat goto "+guardDNAT ||
				rules[3] != "ip daddr 10.96.0.0/16 goto "+classifyVIP ||
				rules[4] != "ct direction original ct original ip daddr 10.96.0.0/16 goto "+classifyVIP ||
				!strings.HasPrefix(rules[5], "ct state { new, established } meta mark & ") {
				t.Fatalf("unsafe authorization order: %v", rules)
			}
		} else if !reflect.DeepEqual(direct, rules) {
			t.Fatalf("direct rules changed with %d grants: %v", n, rules)
		}
		dnat := nft.Table.Chains[guardDNAT].Rules
		if len(dnat) != n+1 || dnat[n].Rule != "goto "+classifyDNAT {
			t.Fatalf("expected %d grant rules followed by terminal DNAT denial, got %v", n, dnat)
		}
	}
}

func TestGuardWithholdsOnlyTheExhaustedVIP(t *testing.T) {
	ctx := context.Background()
	state, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	retired := netip.MustParseAddr("10.96.0.42")
	active := netip.MustParseAddr("10.96.0.43")
	old, err := json.Marshal(generationRecord{Allocation: allocationIdentity{ServiceUID: "old"}, Number: maxGeneration})
	if err != nil {
		t.Fatal(err)
	}
	if err := state.Update(ctx, func(tx store.WriteTx) error {
		return tx.Put([]byte(generationKeyPrefix+retired.String()), old)
	}); err != nil {
		t.Fatal(err)
	}
	nft := knftables.NewFake(knftables.IPv4Family, guardTable)
	guard := &Guard{nft: nft, serviceCIDR: netip.MustParsePrefix("10.96.0.0/16"), podInterfaceGroup: 42,
		vxlanInterface: "misokube-vxlan0", generations: state}
	source := Source{IP: netip.MustParseAddr("10.244.0.5"), IfIndex: 12, IfName: "veth-client"}
	backend := Backend{
		VIP: retired, IP: netip.MustParseAddr("10.244.0.8"), Protocol: corev1.ProtocolTCP,
		Port: 80, TargetPort: 8080, allocation: allocationIdentity{ServiceUID: "replacement"},
		localIfIndex: 15, localIfName: "veth-backend",
	}
	other := backend
	other.VIP = active
	other.allocation = allocationIdentity{ServiceUID: "other-service"}
	policy := Policy{
		Sources:  []Source{source},
		Services: []TenantPolicy{{Sources: []Source{source}, Backends: []Backend{backend, other}}},
	}
	withheld, err := guard.Replace(ctx, policy)
	if err != nil || !reflect.DeepEqual(withheld, map[string]struct{}{retired.String(): {}}) {
		t.Fatalf("withheld VIPs = %v, error = %v", withheld, err)
	}
	for _, entry := range []struct{ kind, name string }{
		{"map", generationMap}, {"set", localBackends}, {"set", "backends_0"},
	} {
		elements, err := nft.ListElements(ctx, entry.kind, entry.name)
		if err != nil || len(elements) != 1 || elements[0].Key[0] != active.String() {
			t.Errorf("%s elements = %v, %v", entry.name, elements, err)
		}
	}
	if len(policy.Services[0].Backends) != 2 || policy.Services[0].Backends[0] != backend {
		t.Fatal("filtering changed the watcher's policy snapshot")
	}
}

func TestGuardInstallsTenantServicePolicy(t *testing.T) {
	ctx := context.Background()
	nft := knftables.NewFake(knftables.IPv4Family, guardTable)
	state, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	guard := &Guard{nft: nft, serviceCIDR: netip.MustParsePrefix("10.96.0.0/16"), podInterfaceGroup: 42,
		vxlanInterface: "misokube-vxlan0", generations: state}
	allocation := allocationIdentity{ServiceUID: "blue-service", AddressUID: "old-address", Tenant: "blue"}
	policy := TenantPolicy{
		Tenant: "blue",
		Sources: []Source{
			{IfIndex: 12, IfName: "veth-client", IP: netip.MustParseAddr("10.244.0.5")},
		},
		Backends: []Backend{
			{
				VIP: netip.MustParseAddr("10.96.0.42"), Protocol: corev1.ProtocolTCP, Port: 80,
				IP: netip.MustParseAddr("10.244.1.5"), TargetPort: 8080, allocation: allocation,
				PodUID: "backend-pod", localIfIndex: 15, localIfName: "veth-backend",
			},
			{
				VIP: netip.MustParseAddr("10.96.0.42"), Protocol: corev1.ProtocolUDP, Port: 5353,
				IP: netip.MustParseAddr("10.244.1.5"), TargetPort: 53, allocation: allocation,
				PodUID: "backend-pod", localIfIndex: 15, localIfName: "veth-backend",
			},
		},
	}
	blueVIP, redVIP := policy.Backends[0].VIP, netip.MustParseAddr("10.96.0.99")
	snapshot := Policy{Services: []TenantPolicy{policy}, Sources: policy.Sources, observed: serviceObservations{
		vips:    []netip.Addr{blueVIP, redVIP},
		owned:   map[string][]netip.Addr{"blue": {blueVIP}, "red": {redVIP}},
		sources: map[string][]Source{"blue": policy.Sources},
	}}
	if _, err := guard.Replace(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	if got, err := nft.ListElements(ctx, "set", "sources_0"); err != nil || len(got) != 1 || !reflect.DeepEqual(got[0].Key, []string{"12", "10.244.0.5"}) {
		t.Fatalf("source elements = %v, %v", got, err)
	}
	if got, err := nft.ListElements(ctx, "set", "reply_sources_0"); err != nil || len(got) != 1 || !reflect.DeepEqual(got[0].Key, []string{"10.244.0.5"}) {
		t.Fatalf("reply source elements = %v, %v", got, err)
	}
	if got, err := nft.ListElements(ctx, "set", localClients); err != nil || len(got) != 1 ||
		!reflect.DeepEqual(got[0].Key, []string{"10.244.0.5", "12", `"veth-client"`}) {
		t.Fatalf("local client elements = %v, %v", got, err)
	}
	if got, err := nft.ListElements(ctx, "set", localBackends); err != nil || len(got) != 1 ||
		!reflect.DeepEqual(got[0].Key, []string{"10.96.0.42", "10.244.1.5", "15", `"veth-backend"`}) {
		t.Fatalf("local backend elements = %v, %v", got, err)
	}
	backends, err := nft.ListElements(ctx, "set", "backends_0")
	if err != nil || len(backends) != 2 {
		t.Fatalf("backend elements = %v, %v", backends, err)
	}
	for i, want := range [][]string{{"10.96.0.42", "tcp", "80", "10.244.1.5", "8080"}, {"10.96.0.42", "udp", "5353", "10.244.1.5", "53"}} {
		if !reflect.DeepEqual(backends[i].Key, want) {
			t.Errorf("backend element %d = %v, want %v", i, backends[i].Key, want)
		}
	}
	dump := nft.Dump()
	if got, err := nft.ListElements(ctx, "set", ownedVIPs); err != nil || len(got) != 2 {
		t.Fatalf("observed owned Service VIPs = %v, %v", got, err)
	}
	if got, err := nft.ListElements(ctx, "set", "owned_vips_0"); err != nil || len(got) != 1 || got[0].Key[0] != blueVIP.String() {
		t.Fatalf("observed Blue VIPs = %v, %v", got, err)
	}
	for _, want := range []string{
		"type filter hook prerouting priority -310",
		`iifname "misokube-vxlan0" meta mark & 0x10000000 == 0 counter drop`,
		`iifname "misokube-vxlan0" meta mark set meta mark & 0xefffffff`,
		"type filter hook prerouting priority -90",
		"ct direction reply ct status dnat ct mark & 0x40000000 != 0 jump authorize_reply",
		"meta iifgroup 42 jump authorize",
		"type filter hook forward priority -90",
		"meta iifgroup 42 meta oifgroup 42 ct direction original ct status dnat ct mark & 0x40000000 != 0 ct original ip daddr . ip daddr . oif . oifname @local_backends goto authorize_generation",
		"meta iifgroup 42 meta oifgroup 42 ct direction original ct status dnat goto drop_service_interface",
		"ct direction reply ct status dnat ct mark & 0x40000000 != 0 ct original ip saddr . oif . oifname @local_clients goto authorize_generation",
		"meta iifgroup 42 jump local_reply_check",
		"ct original ip daddr . ip saddr . iif . iifname @local_backends return",
		"ip saddr != @fresh_sources goto drop_source_lease",
		"ct original ip saddr != @fresh_sources goto drop_source_lease",
		"ct direction reply return",
		"authorize_dnat meta l4proto { tcp, udp } iif . ip saddr @sources_0 ct original ip daddr . meta l4proto . ct original proto-dst . ip daddr . th dport @backends_0 goto authorize_service_request",
		"authorize_service_request jump authorize_generation",
		"authorize_service_request counter return",
		"meta l4proto { tcp, udp } ct original ip saddr @reply_sources_0 ct original ip daddr . meta l4proto . ct original proto-dst . ct reply ip saddr . ct reply proto-src @backends_0 goto authorize_generation",
		"ct original ip daddr vmap @service_generations",
		"authorize_generation goto drop_missing_generation",
		"10.96.0.42 : goto generation_1",
		"ct mark & 0x7fff0000 == 0x40010000 counter return",
		"ct direction original ct status & confirmed == 0 ct mark & 0x7fff0000 == 0 ct mark set ct mark | 0x40010000 counter return",
		"generation_1 goto drop_stale_generation",
		"ip daddr 10.96.0.0/16 goto classify_vip_drop",
		"ct direction original ct original ip daddr 10.96.0.0/16 goto classify_vip_drop",
		"ct direction original ct status dnat goto authorize_dnat",
		"authorize_dnat goto classify_dnat_drop",
		"iif . ip saddr @sources_0 ct original ip daddr . meta l4proto . ct original proto-dst @frontends_0 goto drop_unapproved_backend",
		"ct original ip daddr @tenant_service_vips iif . ip saddr vmap @source_tenant_checks",
		"ct original ip daddr != @owned_vips_0 goto drop_tenant_mismatch",
		"classify_dnat_drop ct original ip daddr @observed_service_vips goto drop_ungranted_vip",
		"classify_vip_drop goto drop_unknown_vip",
		"drop_tenant_mismatch counter drop",
		"ct state { new, established } meta mark & 0x20000000 != 0 counter return",
		`meta mark & 0x20000000 != 0 ip daddr . oif . oifname @local_clients meta mark set meta mark & 0xdfffffff counter return`,
		`meta mark & 0x20000000 != 0 meta iifgroup 42 oifname "misokube-vxlan0" meta mark set meta mark & 0xdfffffff counter return`,
		"meta mark & 0x20000000 != 0 counter drop",
	} {
		if !strings.Contains(dump, want) {
			t.Errorf("missing %q in nftables policy:\n%s", want, dump)
		}
	}
	if _, err := guard.Replace(ctx, Policy{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sources_0", "reply_sources_0", "backends_0"} {
		if got, err := nft.ListElements(ctx, "set", name); err == nil {
			t.Fatalf("withdrawn policy left %s: %v", name, got)
		}
	}
	if !strings.Contains(nft.Dump(), "ip daddr 10.96.0.0/16 goto classify_vip_drop") {
		t.Fatal("empty policy did not keep Service CIDR deny")
	}
	if !strings.Contains(nft.Dump(), `iifname "misokube-vxlan0" meta mark & 0x10000000 == 0 counter drop`) {
		t.Fatal("empty policy lost tunnel ingress protection")
	}
	replyRules := nft.Table.Chains[guardReplies].Rules
	if len(replyRules) != 3 || replyRules[2].Rule != "goto drop_reply_grant" {
		t.Fatalf("empty policy left stale Service replies authorized: %v", replyRules)
	}
	for i := range policy.Backends {
		policy.Backends[i].allocation.AddressUID = "reused-address"
	}
	if _, err := guard.Replace(ctx, snapshot); err != nil {
		t.Fatal(err)
	}
	if dump := nft.Dump(); strings.Contains(dump, "0x40010000") || !strings.Contains(dump, "0x40020000") {
		t.Fatalf("reused Service tuple retained an old generation:\n%s", dump)
	}
}
