package servicepolicy

import (
	"context"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/knftables"
)

func TestGuardInstallsTenantServicePolicy(t *testing.T) {
	ctx := context.Background()
	nft := knftables.NewFake(knftables.IPv4Family, guardTable)
	guard := &Guard{nft: nft, serviceCIDR: netip.MustParsePrefix("10.96.0.0/16"), podInterfaceGroup: 42}
	policy := TenantPolicy{
		Tenant: "blue",
		Sources: []Source{
			{IfIndex: 12, IP: netip.MustParseAddr("10.244.0.5")},
		},
		Backends: []Backend{
			{
				VIP: netip.MustParseAddr("10.96.0.42"), Protocol: corev1.ProtocolTCP, Port: 80,
				IP: netip.MustParseAddr("10.244.1.5"), TargetPort: 8080,
			},
			{
				VIP: netip.MustParseAddr("10.96.0.42"), Protocol: corev1.ProtocolUDP, Port: 5353,
				IP: netip.MustParseAddr("10.244.1.5"), TargetPort: 53,
			},
		},
	}
	if err := guard.Replace(ctx, []TenantPolicy{policy}); err != nil {
		t.Fatal(err)
	}
	if got, err := nft.ListElements(ctx, "set", "sources_0"); err != nil || len(got) != 1 || !reflect.DeepEqual(got[0].Key, []string{"12", "10.244.0.5"}) {
		t.Fatalf("source elements = %v, %v", got, err)
	}
	if got, err := nft.ListElements(ctx, "set", "reply_sources_0"); err != nil || len(got) != 1 || !reflect.DeepEqual(got[0].Key, []string{"10.244.0.5"}) {
		t.Fatalf("reply source elements = %v, %v", got, err)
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
	for _, want := range []string{
		"type filter hook prerouting priority -90",
		"ct direction reply ct status dnat ct mark & 0x40000000 != 0 jump authorize_reply",
		"meta iifgroup 42 jump authorize",
		"ct direction reply return",
		"ct direction original ct status dnat meta l4proto { tcp, udp } iif . ip saddr @sources_0 ct original ip daddr . meta l4proto . ct original proto-dst . ip daddr . th dport @backends_0 ct mark set ct mark | 0x40000000 counter return",
		"meta l4proto { tcp, udp } ct original ip saddr @reply_sources_0 ct original ip daddr . meta l4proto . ct original proto-dst . ct reply ip saddr . ct reply proto-src @backends_0 counter return",
		"ip daddr 10.96.0.0/16 counter drop",
		"ct direction original ct original ip daddr 10.96.0.0/16 counter drop",
		"ct direction original ct status dnat counter drop",
	} {
		if !strings.Contains(dump, want) {
			t.Errorf("missing %q in nftables policy:\n%s", want, dump)
		}
	}
	if err := guard.Replace(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := nft.List(ctx, "set"); err != nil || len(got) != 0 {
		t.Fatalf("withdrawn policy left sets %v, %v", got, err)
	}
	if !strings.Contains(nft.Dump(), "ip daddr 10.96.0.0/16 counter drop") {
		t.Fatal("empty policy did not keep Service CIDR deny")
	}
	replyRules := nft.Table.Chains[guardReplies].Rules
	if len(replyRules) != 1 || replyRules[0].Rule != "counter drop" {
		t.Fatalf("empty policy left stale Service replies authorized: %v", replyRules)
	}
}
