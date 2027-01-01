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
		if _, err := g.Replace(t.Context(), snapshot, 0); err != nil {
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
		reply := nft.Table.Chains[guardReplies].Rules
		if len(dnat) == 0 || len(reply) == 0 || dnat[len(dnat)-1].Rule != "goto "+classifyDNAT ||
			reply[len(reply)-1].Rule != "goto "+dropReplyGrant {
			t.Fatal("index misses must fail closed in both directions")
		}
		if n == 0 {
			if len(dnat) != 1 || len(reply) != 3 || nft.Table.Maps[requestGrants] != nil || nft.Table.Maps[replyGrants] != nil {
				t.Fatal("empty snapshot retained a grant index or candidate rule")
			}
			continue
		}
		if len(dnat) != 2 || dnat[0].Rule != "ct original ip daddr vmap @"+requestGrants ||
			len(reply) != 4 || reply[2].Rule != "ct original ip daddr vmap @"+replyGrants {
			t.Fatalf("expected one dispatch per direction for %d groups", n)
		}
		lastPolicy := snapshot.Services[n-1]
		lastSource, lastVIP := lastPolicy.Sources[0], lastPolicy.Backends[0].VIP.String()
		if nft.Table.Sets["sources_by_vip"].FindElement(fmt.Sprint(lastSource.IfIndex), lastSource.IP.String(), lastVIP) == nil ||
			nft.Table.Sets["reply_sources_by_vip"].FindElement(lastSource.IP.String(), lastVIP) == nil {
			t.Fatal("missing VIP-bound source keys")
		}
		if n > 1 {
			firstVIP := snapshot.Services[0].Backends[0].VIP.String()
			if nft.Table.Sets["sources_by_vip"].FindElement(fmt.Sprint(lastSource.IfIndex), lastSource.IP.String(), firstVIP) != nil ||
				nft.Table.Sets["reply_sources_by_vip"].FindElement(lastSource.IP.String(), firstVIP) != nil {
				t.Fatal("compaction granted a source access to a different VIP")
			}
			if nft.Table.Chains["request_1"] != nil || nft.Table.Chains["reply_1"] != nil {
				t.Fatal("single-scope grants should share one pair of chains")
			}
		}
		for _, name := range []string{requestGrants, replyGrants} {
			entries, err := nft.ListElements(t.Context(), "map", name)
			if err != nil || len(entries) != n {
				t.Fatalf("%s with %d groups has %d entries: %v", name, n, len(entries), err)
			}
			last := snapshot.Services[n-1].Backends[0].VIP
			entry := nft.Table.Maps[name].FindElement(last.String())
			if entry == nil || len(entry.Value) != 1 || !strings.HasPrefix(entry.Value[0], "goto ") {
				t.Fatalf("missing dispatch for %s in %s", last, name)
			}
			chain := nft.Table.Chains[strings.TrimPrefix(entry.Value[0], "goto ")]
			if chain == nil || len(chain.Rules) == 0 ||
				!strings.Contains(chain.Rules[0].Rule, "@backends_by_vip goto ") {
				t.Fatalf("%s did not directly select grant %d", name, n-1)
			}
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
	withheld, err := guard.Replace(ctx, policy, 0)
	if err != nil || !reflect.DeepEqual(withheld, map[string]struct{}{retired.String(): {}}) {
		t.Fatalf("withheld VIPs = %v, error = %v", withheld, err)
	}
	for _, entry := range []struct{ kind, name string }{
		{"map", generationMap}, {"map", requestGrants}, {"map", replyGrants},
		{"set", localBackends}, {"set", "backends_by_vip"},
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
	if _, err := guard.Replace(ctx, snapshot, 0); err != nil {
		t.Fatal(err)
	}
	if got, err := nft.ListElements(ctx, "set", "sources_by_vip"); err != nil || len(got) != 1 || !reflect.DeepEqual(got[0].Key, []string{"12", "10.244.0.5", blueVIP.String()}) {
		t.Fatalf("source elements = %v, %v", got, err)
	}
	if got, err := nft.ListElements(ctx, "set", "reply_sources_by_vip"); err != nil || len(got) != 1 || !reflect.DeepEqual(got[0].Key, []string{"10.244.0.5", blueVIP.String()}) {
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
	backends, err := nft.ListElements(ctx, "set", "backends_by_vip")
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
		"10.96.0.42 : goto request_0",
		"10.96.0.42 : goto reply_0",
		"request_0 meta l4proto { tcp, udp } iif . ip saddr . ct original ip daddr @sources_by_vip ct original ip daddr . meta l4proto . ct original proto-dst . ip daddr . th dport @backends_by_vip goto authorize_service_request",
		"authorize_service_request jump authorize_generation",
		"authorize_service_request counter return",
		"meta l4proto { tcp, udp } ct original ip saddr . ct original ip daddr @reply_sources_by_vip ct original ip daddr . meta l4proto . ct original proto-dst . ct reply ip saddr . ct reply proto-src @backends_by_vip goto authorize_generation",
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
		"iif . ip saddr . ct original ip daddr @sources_by_vip ct original ip daddr . meta l4proto . ct original proto-dst @frontends_by_vip goto drop_unapproved_backend",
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
	if _, err := guard.Replace(ctx, Policy{}, 0); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sources_by_vip", "reply_sources_by_vip", "backends_by_vip"} {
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
	if _, err := guard.Replace(ctx, snapshot, 0); err != nil {
		t.Fatal(err)
	}
	if dump := nft.Dump(); strings.Contains(dump, "0x40010000") || !strings.Contains(dump, "0x40020000") {
		t.Fatalf("reused Service tuple retained an old generation:\n%s", dump)
	}
}

// A shared VIP may have separately scoped grants. Only the matching source
// and backend pair can pass, even when another grant has the same frontend.
func TestGrantDispatchPreservesScopedPairs(t *testing.T) {
	state, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	nft := knftables.NewFake(knftables.IPv4Family, guardTable)
	g := &Guard{nft: nft, serviceCIDR: netip.MustParsePrefix("10.96.0.0/16"), podInterfaceGroup: 42,
		vxlanInterface: "misokube-vxlan0", generations: state}
	a := Source{IP: netip.MustParseAddr("10.244.0.1"), IfIndex: 2, IfName: "va"}
	b := Source{IP: netip.MustParseAddr("10.244.0.2"), IfIndex: 3, IfName: "vb"}
	shared := Backend{VIP: netip.MustParseAddr("10.96.0.1"), IP: netip.MustParseAddr("10.244.1.1"),
		Protocol: corev1.ProtocolTCP, Port: 80, TargetPort: 8080, allocation: allocationIdentity{ServiceUID: "shared"}}
	udp, other, private, second := shared, shared, shared, shared
	udp.Protocol = corev1.ProtocolUDP
	other.IP = netip.MustParseAddr("10.244.1.2")
	private.VIP, private.allocation.ServiceUID = netip.MustParseAddr("10.96.0.2"), "only-a"
	second.VIP, second.allocation.ServiceUID = netip.MustParseAddr("10.96.0.3"), "also-a"
	snapshot := Policy{Sources: []Source{a, b}, Services: []TenantPolicy{
		{Sources: []Source{a}, Backends: []Backend{shared, private, udp, second}},
		{Sources: []Source{b}, Backends: []Backend{other}},
	}}
	// Exercise the same VIP going from one grant to two, then back to one.
	// Neither representation may leave a stale caller in the other one.
	exclusive := Policy{Sources: snapshot.Sources, Services: snapshot.Services[1:]}
	checkExclusive := func() {
		t.Helper()
		if _, err := g.Replace(t.Context(), exclusive, 0); err != nil {
			t.Fatal(err)
		}
		if nft.Table.Sets["sources_by_vip"].FindElement("3", b.IP.String(), shared.VIP.String()) == nil ||
			nft.Table.Sets["reply_sources_by_vip"].FindElement(b.IP.String(), shared.VIP.String()) == nil ||
			nft.Table.Sets["sources_by_vip"].FindElement("2", a.IP.String(), shared.VIP.String()) != nil ||
			nft.Table.Sets["reply_sources_by_vip"].FindElement(a.IP.String(), shared.VIP.String()) != nil {
			t.Fatal("expected only the exclusive source in both directions")
		}
		for _, name := range []string{"sources_0", "reply_sources_0", "sources_1", "reply_sources_1"} {
			if nft.Table.Sets[name] != nil {
				t.Fatalf("stale scoped set %s after withdrawal", name)
			}
		}
	}
	checkExclusive()
	if _, err := g.Replace(t.Context(), snapshot, 0); err != nil {
		t.Fatal(err)
	}
	if nft.Table.Sets["sources_by_vip"] != nil || nft.Table.Sets["reply_sources_by_vip"] != nil {
		t.Fatal("overlap retained an exclusive source key")
	}
	for _, spec := range []struct {
		index, prefix, source, deny string
	}{
		{requestGrants, "request_", "sources_", classifyDNAT},
		{replyGrants, "reply_", "reply_sources_", dropReplyGrant},
	} {
		m := nft.Table.Maps[spec.index]
		if m == nil || len(m.Elements) != 3 {
			t.Fatalf("want one %s entry per VIP", spec.index)
		}
		chainFor := func(vip netip.Addr) string {
			t.Helper()
			elem := m.FindElement(vip.String())
			if elem == nil || len(elem.Value) != 1 || !strings.HasPrefix(elem.Value[0], "goto "+spec.prefix) {
				t.Fatalf("invalid dispatch for %s in %s: %v", vip, spec.index, elem)
			}
			return strings.TrimPrefix(elem.Value[0], "goto ")
		}
		both, single := chainFor(shared.VIP), chainFor(private.VIP)
		if single != chainFor(second.VIP) || both == single {
			t.Fatalf("%s should share chains only for identical candidate groups", spec.index)
		}
		for name, n := range map[string]int{both: 2, single: 1} {
			rules := nft.Table.Chains[name].Rules
			want := n + 1
			if spec.index == requestGrants {
				want += n // frontend diagnostics follow all matching attempts
			}
			if len(rules) != want || rules[len(rules)-1].Rule != "goto "+spec.deny {
				t.Fatalf("incorrect candidate count or terminal action for %s", name)
			}
			for i := range n {
				if !strings.Contains(rules[i].Rule, fmt.Sprintf("@%s%d ", spec.source, i)) ||
					!strings.Contains(rules[i].Rule, fmt.Sprintf("@backends_%d goto ", i)) {
					t.Fatalf("grant pair %d lost in %s: %s", i, name, rules[i].Rule)
				}
			}
		}
	}
	checkExclusive()
}
