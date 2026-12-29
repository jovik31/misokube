//go:build misokube_test_bpffs

package loader

import (
	"net/netip"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func checkClientAffinity(t *testing.T) {
	for _, protocol := range []struct {
		name string
		id   uint8
	}{{"tcp", unix.IPPROTO_TCP}, {"udp", unix.IPPROTO_UDP}} {
		t.Run(protocol.name, func(t *testing.T) {
			checkAffinityProtocol(t, protocol.id)
		})
	}
}

func checkAffinityProtocol(t *testing.T, protocol uint8) {
	const (
		first  = 0x1111111100000007
		second = 0x2222222200000007
	)
	f := newDirectFixture(t, "pod", "red")
	client := ServiceMember{IP: netip.MustParseAddr("10.244.1.7"), IfIndex: 1, Group: 7}
	svc := ServiceFrontend{
		VIP: netip.MustParseAddr("10.96.0.13"), Port: 81, Protocol: protocol, Group: client.Group,
		Count: 1, AffinityID: 0x1234567887654321, AffinityTimeoutSeconds: 300, BackendIDs: []uint64{first},
	}
	copy(f.packet[30:34], svc.VIP.AsSlice())
	if protocol == unix.IPPROTO_UDP {
		f.packet[23], f.packet[39] = protocol, 20
	}
	key := tcFirewallServiceAffinityKey{
		Allocation: svc.AffinityID, Source: f.src, Vip: ipToU32(svc.VIP.AsSlice()),
		Ifindex: client.IfIndex, Port: svc.Port, Protocol: protocol,
	}
	read := func() tcFirewallServiceAffinityBinding {
		t.Helper()
		var got tcFirewallServiceAffinityBinding
		if err := f.affinity.Lookup(key, &got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	check := func(slot uint32) {
		t.Helper()
		if got := f.slotMark(t, f.packet, netlink.TC_ACT_OK) >> 16; got != slot {
			t.Fatalf("selected slot %d, want %d", got, slot)
		}
	}
	f.selectRows(t, []ServiceFrontend{svc}, client)
	check(1)
	if binding := read(); binding.Backend != first || binding.Timeout != uint64(300*time.Second) {
		t.Fatalf("wrong initial binding %+v", binding)
	}
	// A new endpoint sorts before the current one and the grant group is
	// renumbered. Only the stable backend identity should pin this client.
	svc.Count, svc.BackendIDs = 2, []uint64{second, first}
	svc.Group, client.Group = 19, 19
	f.selectRows(t, []ServiceFrontend{svc}, client)
	for port := byte(10); port < 40; port++ {
		f.packet[35] = port
		check(2)
	}
	// The cache can neither grant nor refresh access after withdrawal.
	before := read()
	f.selectRows(t, []ServiceFrontend{svc})
	check(0)
	if got := read(); got != before {
		t.Fatalf("unauthorized packet changed binding from %+v to %+v", before, got)
	}
	svc.Count, svc.BackendIDs = 1, []uint64{second}
	f.selectRows(t, []ServiceFrontend{svc}, client)
	check(1)
	if got := read().Backend; got != second {
		t.Fatalf("retired backend still selected: %#x", got)
	}

	// Find the normal hash choice once. Seed the opposite choice to make
	// every timeout and allocation assertion deterministic on this kernel.
	svc.Count, svc.BackendIDs = 2, []uint64{first, second}
	plain := svc
	plain.AffinityID, plain.AffinityTimeoutSeconds, plain.BackendIDs = 0, 0, nil
	f.selectRows(t, []ServiceFrontend{plain}, client)
	fallback := f.slotMark(t, f.packet, netlink.TC_ACT_OK) >> 16
	if fallback != 1 && fallback != 2 {
		t.Fatalf("invalid normal hash slot %d", fallback)
	}
	preferred := 3 - fallback
	seed := func(oldTimeout time.Duration) {
		t.Helper()
		var now unix.Timespec
		if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
			t.Fatal(err)
		}
		binding := tcFirewallServiceAffinityBinding{
			Backend:  svc.BackendIDs[preferred-1],
			LastSeen: uint64(now.Nano() - int64(2*time.Second)), Timeout: uint64(oldTimeout),
		}
		if err := f.affinity.Put(key, binding); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name string
		old  time.Duration
		next uint32
		want uint32
	}{
		{"refresh", time.Minute, 300, preferred},
		{"expired", time.Second, 1, fallback},
		{"shorter-timeout", time.Minute, 1, fallback},
		{"longer-after-expiry", time.Second, 300, fallback},
	} {
		svc.AffinityTimeoutSeconds = tc.next
		f.selectRows(t, []ServiceFrontend{svc}, client)
		seed(tc.old)
		start := read().LastSeen
		check(tc.want)
		got := read()
		if got.Backend != svc.BackendIDs[tc.want-1] || got.LastSeen <= start || got.Timeout != uint64(tc.next)*uint64(time.Second) {
			t.Fatalf("%s left incorrect binding %+v", tc.name, got)
		}
	}
	seed(time.Minute)
	svc.AffinityID ^= 1 << 48
	f.selectRows(t, []ServiceFrontend{svc}, client)
	check(fallback)
	if got := read().Backend; got != svc.BackendIDs[preferred-1] {
		t.Fatal("a new allocation rewrote the old allocation's binding")
	}
	key.Allocation = svc.AffinityID
	if got := read().Backend; got != svc.BackendIDs[fallback-1] {
		t.Fatal("new allocation inherited an old binding")
	}
	// A malformed snapshot lacks the forward mapping for a new client.
	svc.AffinityID++
	rows, err := serviceSelectorRows([]ServiceFrontend{svc}, []ServiceMember{client})
	if err != nil {
		t.Fatal(err)
	}
	for k := range rows {
		if k.Kind == selectorSlotBackend {
			delete(rows, k)
		}
	}
	if _, err := publishServiceSelectors(f.selectors, rows); err != nil {
		t.Fatal(err)
	}
	check(0)
}
