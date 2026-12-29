//go:build misokube_test_bpffs

package loader

import (
	"net"
	"net/netip"
	"os"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func TestIntegrationServiceSelectorPin(t *testing.T) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("requires isolated eBPF integration container")
	}
	if err := ReplaceServiceSelectors([]ServiceFrontend{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := CheckServiceSelectors(); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceServiceSelectors([]ServiceFrontend{{}}, nil); err == nil {
		t.Fatal("invalid snapshot published")
	}
	if err := CheckServiceSelectors(); err != nil {
		t.Fatal("failed build changed active Service selectors", err)
	}
	// The production Pod loader, VXLAN loader and publisher must all bind
	// the same outer map. The inner map is replaced on each policy change.
	opts := &ebpf.CollectionOptions{MapReplacements: make(map[string]*ebpf.Map)}
	pod, err := addServiceSelectorsReplacement(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer pod.Close()
	node, err := addServiceSelectorsReplacement(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer node.Close()
	if err := verifySameKernelMap(pod, opts.MapReplacements[serviceSelectorsName]); err != nil {
		t.Fatal(err)
	}
	if _, err := publishServiceSelectors(node, make(map[selectorKey]selectorValue)); err != nil {
		t.Fatal(err)
	}
	if err := CheckServiceSelectors(); err == nil {
		t.Fatal("lost selector identity was accepted")
	}
	for range 2 {
		if err := ReplaceServiceSelectors(nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := CheckServiceSelectors(); err == nil {
			t.Fatal("disabled selectors were accepted")
		}
	}
}

func (f *directFixture) selectRows(t *testing.T, frontends []ServiceFrontend, members ...ServiceMember) {
	t.Helper()
	rows, err := serviceSelectorRows(frontends, members)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishServiceSelectors(f.selectors, rows); err != nil {
		t.Fatal(err)
	}
}

func checkServiceSlots(t *testing.T) {
	f := newDirectFixture(t, "pod", "red")
	vip := netip.MustParseAddr("10.96.0.13")
	copy(f.packet[30:34], vip.AsSlice())
	client := ServiceMember{IP: netip.MustParseAddr("10.244.1.7"), IfIndex: 1, Group: 7}
	tcp := ServiceFrontend{VIP: vip, Protocol: unix.IPPROTO_TCP, Port: 81, Group: 7, Count: 1}
	udp := ServiceFrontend{VIP: vip, Protocol: unix.IPPROTO_UDP, Port: 81, Group: 8, Count: 1}
	const unrelated = 0x40000042
	const spoof = 0x0fff0000
	run := func() uint32 {
		t.Helper()
		// struct __sk_buff starts with len, pkt_type, mark.
		var in, out [48]uint32
		in[2] = unrelated | spoof
		got, err := f.program.Run(&ebpf.RunOptions{Data: f.packet, Context: &in, ContextOut: &out})
		if err != nil || netlink.TcAct(got) != netlink.TC_ACT_OK || out[2]&^spoof != unrelated {
			t.Fatalf("got %s, mark %#x, error %v", netlink.TcAct(got), out[2], err)
		}
		return out[2] & spoof
	}
	check := func(want uint32) {
		t.Helper()
		if got := run(); got != want {
			t.Fatalf("got slot mark %#x, want %#x", got, want)
		}
	}
	check(spoof) // kube-proxy mode preserves unrelated marks.
	f.selectRows(t, []ServiceFrontend{})
	check(0)
	wrongLink := client
	wrongLink.IfIndex++
	f.selectRows(t, []ServiceFrontend{tcp, udp}, wrongLink)
	check(0)
	f.selectRows(t, []ServiceFrontend{tcp, udp}, client)
	check(1 << 16)
	stale := f.source
	stale.Tenant, _ = tcFirewallTenantConstants("blue")
	putDirectValue(t, f.pods, f.src, stale)
	f.check(t, netlink.TC_ACT_SHOT)
	putDirectValue(t, f.pods, f.src, f.source)
	f.packet[14] = 0x44
	f.check(t, netlink.TC_ACT_SHOT)
	f.packet[14] = 0x45
	for _, field := range []struct {
		offset int
		value  byte
	}{
		{37, 82},   // another destination port
		{33, 99},   // another VIP
		{20, 0x20}, // first fragment
		{21, 1},    // non-first fragment
		{46, 0x40}, // short TCP header
		{17, 100},  // truncated IPv4 packet
	} {
		saved := f.packet[field.offset]
		f.packet[field.offset] = field.value
		check(0)
		f.packet[field.offset] = saved
	}
	f.packet[23], f.packet[39] = unix.IPPROTO_UDP, 20
	check(0) // UDP grant is for a different group.
	client.Group = udp.Group
	f.selectRows(t, []ServiceFrontend{tcp, udp}, client)
	check(1 << 16)
	f.packet[39] = 7
	check(0)
	f.packet[39] = 20
	f.packet[29]++
	f.check(t, netlink.TC_ACT_SHOT)
	f.packet[29]--
	udp.Count = 3
	f.selectRows(t, []ServiceFrontend{udp}, client)
	slots := map[uint32]bool{}
	for port := byte(1); port <= 96; port++ {
		f.packet[35] = port
		slot := run() >> 16
		if slot < 1 || slot > 3 || run()>>16 != slot {
			t.Fatalf("unstable or out-of-range slot %d for source port %d", slot, port)
		}
		slots[slot] = true
	}
	if len(slots) != 3 {
		t.Fatalf("expected all three slots to be used, got %v", slots)
	}
	f.selectRows(t, nil)
	check(spoof)
}

func checkHostDNS(t *testing.T) {
	f := newDirectFixture(t, "vxlan", defaultTenantName)
	if err := f.pods.Delete(f.src); err != nil {
		t.Fatal(err)
	}
	mac := [6]byte{2, 0, 0, 0, 1, 1}
	copy(f.packet[6:12], mac[:])
	f.packet[37] = 53
	putDirectValue(t, f.peers, f.src, mac)
	putDirectValue(t, f.dns, f.dst, uint8(1))
	f.check(t, netlink.TC_ACT_SHOT) // kube-proxy mode
	f.selectRows(t, []ServiceFrontend{})
	f.check(t, netlink.TC_ACT_OK)
	f.packet[23], f.packet[39] = unix.IPPROTO_UDP, 20
	f.check(t, netlink.TC_ACT_OK)
	for _, offset := range []int{6, 29, 37, 21} { // MAC, VTEP IP, port, fragment
		f.packet[offset]++
		f.check(t, netlink.TC_ACT_SHOT)
		f.packet[offset]--
	}
	// A remote DNS backend cannot initiate a connection to a host. The
	// receiving host must have a matching marked conntrack reply tuple.
	if err := f.pods.Delete(f.dst); err != nil {
		t.Fatal(err)
	}
	if err := f.dns.Delete(f.dst); err != nil {
		t.Fatal(err)
	}
	putDirectValue(t, f.pods, f.src, f.source)
	putDirectValue(t, f.dns, f.src, uint8(1))
	f.packet[35], f.packet[37] = 53, 80
	f.check(t, netlink.TC_ACT_SHOT)

	// Only seed ephemeral conntrack entries in the disposable test network.
	links, err := netlink.LinkList()
	if err != nil || len(links) != 1 || links[0].Attrs().Name != "lo" {
		t.Fatal("requires a loopback-only network namespace")
	}
	backend, host := net.IP(f.packet[26:30]), net.IP(f.packet[30:34])
	const hostMark = 1<<15 | 3<<16 // host proxy and generation 3
	for i, mark := range []uint32{0, hostMark | 1<<30, hostMark | 1<<31, hostMark} {
		f.packet[37] = 80 + byte(i)
		port := uint16(f.packet[37])
		flow := netlink.ConntrackFlow{
			FamilyType: netlink.FAMILY_V4, Mark: mark, TimeOut: 5,
			Forward: netlink.IPTuple{Protocol: unix.IPPROTO_UDP, SrcIP: host, SrcPort: port, DstIP: net.IP{10, 96, 0, 10}, DstPort: 53},
			Reverse: netlink.IPTuple{Protocol: unix.IPPROTO_UDP, SrcIP: backend, SrcPort: 53, DstIP: host, DstPort: port},
		}
		if err := netlink.ConntrackCreate(netlink.ConntrackTable, netlink.FAMILY_V4, &flow); err != nil {
			t.Fatal(err)
		}
		if mark == hostMark {
			f.check(t, netlink.TC_ACT_OK)
			f.selectRows(t, nil)
		}
		f.check(t, netlink.TC_ACT_SHOT)
	}
}
