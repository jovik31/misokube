package loader

import (
	"encoding/binary"
	"net/netip"
	"testing"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

func TestServiceSelectorABI(t *testing.T) {
	want := serviceSelectors.spec
	if binary.Size(selectorKey{}) != int(want.InnerMap.KeySize) ||
		binary.Size(selectorValue{}) != int(want.InnerMap.ValueSize) {
		t.Fatal("selector Go types disagree with the inner map")
	}
	for _, load := range []func() (*ebpf.CollectionSpec, error){loadTcFirewallService, loadNodeRouterService} {
		spec, err := load()
		if err != nil {
			t.Fatal(err)
		}
		got := spec.Maps[serviceSelectorsName]
		if got == nil || got.Type != want.Type || got.KeySize != want.KeySize ||
			got.ValueSize != want.ValueSize || got.MaxEntries != want.MaxEntries ||
			got.Pinning != ebpf.PinNone || got.InnerMap == nil {
			t.Fatalf("unexpected selector outer map: %v", got)
		}
		a, b := got.InnerMap, want.InnerMap
		if a.Type != b.Type || a.KeySize != b.KeySize || a.ValueSize != b.ValueSize ||
			a.MaxEntries != b.MaxEntries || a.Flags != b.Flags {
			t.Fatalf("selector snapshot map got %v, want %v", a, b)
		}
	}
}

func TestServiceSelectorRows(t *testing.T) {
	disabled, err := serviceSelectorRows(nil, nil)
	if disabled != nil || err != nil {
		t.Fatalf("disable got %v, %v", disabled, err)
	}
	empty, err := serviceSelectorRows([]ServiceFrontend{}, nil)
	if empty == nil || len(empty) != 0 || err != nil {
		t.Fatalf("withdraw got %v, %v", empty, err)
	}
	ip := netip.MustParseAddr("10.244.1.5")
	vip := netip.MustParseAddr("10.96.2.3")
	tcp := ServiceFrontend{vip, unix.IPPROTO_TCP, 443, 7, ServiceSlotMax}
	udp := ServiceFrontend{vip, unix.IPPROTO_UDP, 443, 9, 1}
	client := ServiceMember{ip, 12, 7}
	rows, err := serviceSelectorRows([]ServiceFrontend{tcp, udp}, []ServiceMember{client, {ip, 12, 9}})
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("got %d selector rows, want 4", len(rows))
	}
	for _, frontend := range []ServiceFrontend{tcp, udp} {
		key := selectorKey{IP: [4]byte{10, 96, 2, 3}, Port: 443, Protocol: frontend.Protocol}
		if rows[key] != (selectorValue{frontend.Group, uint32(frontend.Count)}) {
			t.Errorf("wrong frontend row for %v", frontend)
		}
		if _, ok := rows[selectorKey{IP: ip.As4(), Group: frontend.Group, IfIndex: 12}]; !ok {
			t.Errorf("missing member for group %d", frontend.Group)
		}
	}
	for _, invalid := range []ServiceFrontend{
		{ip, 1, 53, 1, 1}, {ip, 6, 0, 1, 1}, {ip, 6, 53, 0, 1},
		{ip, 6, 53, 1, 0}, {ip, 6, 53, 1, ServiceSlotMax + 1},
		{netip.IPv4Unspecified(), 6, 53, 1, 1}, {netip.IPv6Loopback(), 6, 53, 1, 1},
		tcp, {vip, unix.IPPROTO_TCP, 443, 9, 1},
	} {
		if _, err := serviceSelectorRows([]ServiceFrontend{tcp, invalid}, []ServiceMember{client}); err == nil {
			t.Errorf("accepted invalid or duplicate frontend %+v", invalid)
		}
	}
	for _, invalid := range []ServiceMember{
		{ip, 0, 1}, {ip, ^uint32(0), 1}, {ip, 1, 0},
		{netip.IPv4Unspecified(), 1, 1}, {netip.IPv6Loopback(), 1, 1}, client,
	} {
		if _, err := serviceSelectorRows([]ServiceFrontend{tcp}, []ServiceMember{client, invalid}); err == nil {
			t.Errorf("accepted invalid or duplicate member %+v", invalid)
		}
	}
	if _, err := serviceSelectorRows(nil, []ServiceMember{client}); err == nil {
		t.Fatal("accepted members without enabled selectors")
	}
}

func TestServiceSelectorCapacity(t *testing.T) {
	// Use valid, distinct keys on both sides of the limit. A duplicate or
	// malformed record must not hide a missing combined capacity check.
	vip := netip.MustParseAddr("10.96.2.3")
	frontends := make([]ServiceFrontend, selectorCapacity-1)
	for i := range frontends {
		frontends[i] = ServiceFrontend{vip, unix.IPPROTO_TCP, uint16(i + 1), 9, 1}
	}
	clients := []ServiceMember{
		{netip.MustParseAddr("10.244.1.5"), 12, 9},
		{netip.MustParseAddr("10.244.1.6"), 13, 9},
	}
	rows, err := serviceSelectorRows(frontends, clients[:1])
	if err != nil || len(rows) != selectorCapacity {
		t.Fatalf("at capacity got %d rows, error %v", len(rows), err)
	}
	if rows, err := serviceSelectorRows(frontends, clients); err == nil || rows != nil {
		t.Fatalf("over capacity got %d rows, error %v", len(rows), err)
	}
}
