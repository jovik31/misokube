package loader

import (
	"encoding/binary"
	"maps"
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

func TestClientAffinityABI(t *testing.T) {
	spec, err := loadTcFirewallService()
	if err != nil {
		t.Fatal(err)
	}
	got, want := spec.Maps[serviceAffinityName], serviceAffinity.spec
	if got == nil || got.Type != want.Type || got.MaxEntries != want.MaxEntries ||
		got.Flags != want.Flags || got.KeySize != want.KeySize || got.ValueSize != want.ValueSize ||
		binary.Size(tcFirewallServiceAffinityKey{}) != int(want.KeySize) ||
		binary.Size(tcFirewallServiceAffinityBinding{}) != int(want.ValueSize) {
		t.Fatalf("client affinity cache is incompatible: got %v, want %v", got, want)
	}
}

func TestClientAffinityRows(t *testing.T) {
	frontend := ServiceFrontend{
		VIP: netip.MustParseAddr("10.96.2.3"), Protocol: unix.IPPROTO_TCP, Port: 443, Group: 7, Count: 2,
		AffinityID: 0x1122334455667788, AffinityTimeoutSeconds: 86400,
		BackendIDs: []uint64{0xaabbccdd12345678, 0xeeff000012345678},
	}
	rows, err := serviceSelectorRows([]ServiceFrontend{frontend}, nil)
	if err != nil || len(rows) != 6 {
		t.Fatalf("got %d rows, error %v", len(rows), err)
	}
	key := selectorKey{IP: frontend.VIP.As4(), Port: frontend.Port, Protocol: frontend.Protocol}
	if rows[key].Count != 86400<<12|2 {
		t.Fatal("invalid timeout and count encoding")
	}
	key.Kind = selectorAllocation
	if rows[key] != (selectorValue{0x55667788, 0x11223344}) {
		t.Fatal("incorrect allocation identity")
	}
	for i, high := range []uint32{0xaabbccdd, 0xeeff0000} {
		slot := uint32(i + 1)
		key.Kind, key.Group, key.IfIndex = selectorSlotBackend, slot, 0
		if rows[key] != (selectorValue{0x12345678, high}) {
			t.Fatalf("wrong backend at slot %d", slot)
		}
		key.Kind, key.Group, key.IfIndex = selectorBackendSlot, 0x12345678, high
		if rows[key].Count != slot {
			t.Fatalf("backend lost reverse mapping to slot %d", slot)
		}
	}
	for _, mutate := range []func(*ServiceFrontend){
		func(f *ServiceFrontend) { f.AffinityTimeoutSeconds = 86401 },
		func(f *ServiceFrontend) { f.AffinityTimeoutSeconds = 0 },
		func(f *ServiceFrontend) { f.AffinityID = 0 },
		func(f *ServiceFrontend) { f.BackendIDs = []uint64{1} },
		func(f *ServiceFrontend) { f.BackendIDs = []uint64{1, 0} },
		func(f *ServiceFrontend) { f.BackendIDs = []uint64{1, 1} },
	} {
		bad := frontend
		mutate(&bad)
		if _, err := serviceSelectorRows([]ServiceFrontend{bad}, nil); err == nil {
			t.Fatalf("invalid affinity accepted: %+v", bad)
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
	tcp := ServiceFrontend{VIP: vip, Protocol: unix.IPPROTO_TCP, Port: 443, Group: 7, Count: ServiceSlotMax}
	udp := ServiceFrontend{VIP: vip, Protocol: unix.IPPROTO_UDP, Port: 443, Group: 9, Count: 1}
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
	for _, mutate := range []func(*ServiceFrontend){
		func(f *ServiceFrontend) { f.Protocol = 1 },
		func(f *ServiceFrontend) { f.Port = 0 },
		func(f *ServiceFrontend) { f.Group = 0 },
		func(f *ServiceFrontend) { f.Count = 0 },
		func(f *ServiceFrontend) { f.Count = ServiceSlotMax + 1 },
		func(f *ServiceFrontend) { f.VIP = netip.IPv4Unspecified() },
		func(f *ServiceFrontend) { f.VIP = netip.IPv6Loopback() },
		func(f *ServiceFrontend) { *f = tcp },
		func(f *ServiceFrontend) { f.Protocol = unix.IPPROTO_TCP },
	} {
		invalid := udp
		mutate(&invalid)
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

func TestNativeInfrastructureMarker(t *testing.T) {
	s := nativeFixture()
	// Host and Pod listeners share a DNS tuple. Add a second Pod protocol
	// to ensure a marker applies only to the frontend that requested it.
	tcp := s.Frontends[0]
	tcp.Protocol = unix.IPPROTO_TCP
	s.Frontends = append(s.Frontends, tcp)
	ordinary, err := nativeRows(s)
	if err != nil {
		t.Fatal(err)
	}
	for k := range ordinary {
		if k.Kind == 21 {
			t.Fatalf("ordinary DNS tuple created an infrastructure marker: %+v", k)
		}
	}
	pod := &s.Frontends[0]
	pod.Infrastructure = true
	rows, err := nativeRows(s)
	if err != nil {
		t.Fatal(err)
	}
	key := selectorKey{Kind: 21, IP: pod.VIP.As4(), Port: pod.Port, Protocol: pod.Protocol}
	if v, ok := rows[key]; !ok || v != (selectorValue{}) {
		t.Fatalf("missing or malformed infrastructure marker for %+v: %+v", key, v)
	}
	delete(rows, key)
	if !maps.Equal(rows, ordinary) {
		t.Fatal("infrastructure classification changed the grants or marked a different transport")
	}
	for _, path := range []uint8{ServiceHost, ServiceNodePort} {
		invalid := *pod
		invalid.Path = path
		if _, err := serviceSelectorRows([]ServiceFrontend{invalid}, s.Members); err == nil {
			t.Fatalf("accepted infrastructure marker on path %d", path)
		}
	}
}

func TestServiceSelectorCapacity(t *testing.T) {
	// Use valid, distinct keys on both sides of the limit. A duplicate or
	// malformed record must not hide a missing combined capacity check.
	vip := netip.MustParseAddr("10.96.2.3")
	frontends := make([]ServiceFrontend, selectorCapacity-1)
	for i := range frontends {
		frontends[i] = ServiceFrontend{VIP: vip, Protocol: unix.IPPROTO_TCP, Port: uint16(i + 1), Group: 9, Count: 1}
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
	frontends[0].Infrastructure = true
	if rows, err := serviceSelectorRows(frontends, clients[:1]); err == nil || rows != nil {
		t.Fatal("infrastructure marker did not count toward the snapshot limit")
	}
	frontends[0].Infrastructure = false
	frontends[0].AffinityTimeoutSeconds = 1
	frontends[0].AffinityID = 10
	frontends[0].BackendIDs = []uint64{20}
	if rows, err := serviceSelectorRows(frontends, clients[:1]); err == nil || rows != nil {
		t.Fatal("affinity metadata did not count toward the snapshot limit")
	}
}
