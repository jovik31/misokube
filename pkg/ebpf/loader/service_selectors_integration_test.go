//go:build misokube_test_bpffs

package loader

import (
	"net"
	"net/netip"
	"os"
	"slices"
	"sync"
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
	// An attached TC program still holds a reference after the pin is lost.
	// Both renewal and publication must fail until the same map is restored.
	if err := node.Unpin(); err != nil {
		t.Fatal(err)
	}
	if err := CheckServiceSelectors(); err == nil {
		t.Fatal("accepted a missing outer pin")
	}
	if err := ReplaceServiceSelectors([]ServiceFrontend{}, nil); err == nil {
		t.Fatal("published to a different selector map after pin loss")
	}
	if err := node.Pin(serviceSelectors.path); err != nil {
		t.Fatal(err)
	}
	if err := CheckServiceSelectors(); err != nil {
		t.Fatal("restored pin rejected", err)
	}
	cache, err := serviceAffinity.open(false)
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	if err := cache.Unpin(); err != nil {
		t.Fatal(err)
	}
	if err := CheckServiceSelectors(); err == nil {
		t.Fatal("accepted a missing ClientIP affinity pin")
	}
	previous := activeSelectors.Load().id
	if err := ReplaceServiceSelectors([]ServiceFrontend{}, nil); err == nil {
		t.Fatal("unexpected success with lost ClientIP affinity pin")
	}
	var current ebpf.MapID
	if err := pod.Lookup(uint32(0), &current); err != nil || current == previous {
		t.Fatalf("affinity pin loss prevented deny-only withdrawal: %d -> %d, %v", previous, current, err)
	}
	if err := cache.Pin(serviceAffinity.path); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceServiceSelectors([]ServiceFrontend{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := CheckServiceSelectors(); err != nil {
		t.Fatal("restored affinity pin rejected", err)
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

const selectorMask = 0x0fff0000

func (f *directFixture) slotMark(t *testing.T, packet []byte, want netlink.TcAct) uint32 {
	t.Helper()
	// struct __sk_buff starts with len, pkt_type, mark. Preload both a
	// forged slot and the direct forwarding bit on every Service request.
	const unrelated = 0x40000042
	var in, out [48]uint32
	in[2] = unrelated | selectorMask | 1<<29
	got, err := f.program.Run(&ebpf.RunOptions{Data: packet, Context: &in, ContextOut: &out})
	if err != nil || netlink.TcAct(got) != want || out[2]&^selectorMask != unrelated {
		t.Fatalf("got %s, mark %#x, error %v, want %s and only unrelated bits outside the slot", netlink.TcAct(got), out[2], err, want)
	}
	return out[2] & selectorMask
}

func checkServiceSlots(t *testing.T) {
	f := newDirectFixture(t, "pod", "red")
	vip := netip.MustParseAddr("10.96.0.13")
	copy(f.packet[30:34], vip.AsSlice())
	client := ServiceMember{IP: netip.MustParseAddr("10.244.1.7"), IfIndex: 1, Group: 7}
	tcp := ServiceFrontend{VIP: vip, Protocol: unix.IPPROTO_TCP, Port: 81, Group: 7, Count: 1}
	udp := ServiceFrontend{VIP: vip, Protocol: unix.IPPROTO_UDP, Port: 81, Group: 8, Count: 1}
	run := func() uint32 { return f.slotMark(t, f.packet, netlink.TC_ACT_OK) }
	check := func(want uint32) {
		t.Helper()
		if got := run(); got != want {
			t.Fatalf("got slot mark %#x, want %#x", got, want)
		}
	}
	check(selectorMask) // kube-proxy mode preserves unrelated marks.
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
	t.Run("tcp", func(t *testing.T) { checkSelectorHeaders(t, f, tcp, client) })
	t.Run("udp", func(t *testing.T) { checkSelectorHeaders(t, f, udp, client) })
	t.Run("snapshot-swap", func(t *testing.T) { checkSelectorSwap(t, f, tcp, udp, client) })
	t.Run("invalid-rows", func(t *testing.T) { checkInvalidSelectorRows(t, f, tcp, client) })
	f.selectRows(t, []ServiceFrontend{tcp, udp}, client)
	f.packet[23], f.packet[39] = unix.IPPROTO_UDP, 20
	check(0) // UDP grant is for a different group.
	client.Group = udp.Group
	f.selectRows(t, []ServiceFrontend{tcp, udp}, client)
	check(1 << 16)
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
	check(selectorMask)
}

func checkSelectorHeaders(t *testing.T, f *directFixture, frontend ServiceFrontend, client ServiceMember) {
	client.Group = frontend.Group
	f.selectRows(t, []ServiceFrontend{frontend}, client)
	base := slices.Clone(f.packet)
	if frontend.Protocol == unix.IPPROTO_UDP {
		base[23], base[39] = unix.IPPROTO_UDP, 20
	}
	test := func(name string, packet []byte, want netlink.TcAct, slot uint32) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			if got := f.slotMark(t, packet, want); got != slot<<16 {
				t.Fatalf("selected slot %d, want %d", got>>16, slot)
			}
		})
	}
	change := func(name string, offset int, value byte) {
		packet := slices.Clone(base)
		packet[offset] = value
		test(name, packet, netlink.TC_ACT_OK, 0)
	}
	test("valid", base, netlink.TC_ACT_OK, 1)
	df := slices.Clone(base)
	df[20] = 0x40
	test("dont-fragment", df, netlink.TC_ACT_OK, 1)
	// A four-byte IPv4 option changes the location of both ports. Include
	// zero padding so parsing the original offset would find port zero.
	options := slices.Insert(slices.Clone(base), 34, 0, 0, 0, 0)
	options[14], options[17] = 0x46, 44
	test("ip-options", options, netlink.TC_ACT_OK, 1)
	short := slices.Clone(base)
	short[14] = 0x44
	test("short-ihl", short, netlink.TC_ACT_SHOT, 0)
	// BPF_PROG_TEST_RUN requires the complete fixed IPv4 header before
	// dispatch. Truncate the variable part to exercise the parser in TC.
	test("truncated-ip-options", options[:35], netlink.TC_ACT_OK, 0)
	test("missing-ports", base[:36], netlink.TC_ACT_OK, 0)
	change("wrong-version", 14, 0x65)
	change("ihl-past-end", 14, 0x4f)
	change("total-below-ihl", 17, 19)
	change("total-past-end", 17, 41)
	change("more-fragments", 20, 0x20)
	change("fragment-offset", 21, 1)
	change("unsupported-protocol", 23, unix.IPPROTO_SCTP)
	change("another-vip", 33, 99)
	change("zero-source-port", 35, 0)
	change("zero-destination-port", 37, 0)
	change("another-port", 37, 82)
	if frontend.Protocol == unix.IPPROTO_TCP {
		change("invalid-data-offset", 46, 0x40)
		change("data-offset-past-end", 46, 0x60)
		change("short-ip-payload", 17, 39)
	} else {
		change("short-udp-length", 39, 7)
		change("udp-length-below-payload", 39, 19)
		change("udp-length-past-end", 39, 21)
		minimum := slices.Clone(base[:42])
		minimum[17], minimum[39] = 28, 8
		test("empty-datagram", minimum, netlink.TC_ACT_OK, 1)
	}
}

func checkInvalidSelectorRows(t *testing.T, f *directFixture, frontend ServiceFrontend, client ServiceMember) {
	// Bypass Go validation to exercise the kernel's own bounds checks.
	fk := selectorKey{IP: frontend.VIP.As4(), Port: frontend.Port, Protocol: frontend.Protocol}
	mk := selectorKey{IP: client.IP.As4(), IfIndex: client.IfIndex}
	for _, invalid := range []selectorValue{{Group: 0, Count: 1}, {Group: 7, Count: 0}, {Group: 7, Count: ServiceSlotMax + 1}} {
		mk.Group = invalid.Group
		if _, err := publishServiceSelectors(f.selectors, map[selectorKey]selectorValue{fk: invalid, mk: {}}); err != nil {
			t.Fatal(err)
		}
		if mark := f.slotMark(t, f.packet, netlink.TC_ACT_OK); mark != 0 {
			t.Fatalf("invalid selector %+v produced mark %#x", invalid, mark)
		}
	}
}

func checkSelectorSwap(t *testing.T, f *directFixture, tcp, udp ServiceFrontend, client ServiceMember) {
	// The same VIP:port only allows UDP in either snapshot. Swapping the
	// group numbers exposes any lookup that combines rows across snapshots.
	var snapshots [2]map[selectorKey]selectorValue
	for i := range snapshots {
		client.Group = udp.Group
		rows, err := serviceSelectorRows([]ServiceFrontend{tcp, udp}, []ServiceMember{client})
		if err != nil {
			t.Fatal(err)
		}
		snapshots[i] = rows
		tcp.Group, udp.Group = udp.Group, tcp.Group
	}
	datagram := slices.Clone(f.packet)
	datagram[23], datagram[39] = unix.IPPROTO_UDP, 20
	if _, err := publishServiceSelectors(f.selectors, snapshots[0]); err != nil {
		t.Fatal(err)
	}
	var writers sync.WaitGroup
	done := make(chan error, 1)
	writers.Go(func() {
		for i := range 12 {
			if _, err := publishServiceSelectors(f.selectors, snapshots[(i+1)%2]); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	})
	defer writers.Wait()
	for {
		tcpMark := f.slotMark(t, f.packet, netlink.TC_ACT_OK)
		udpMark := f.slotMark(t, datagram, netlink.TC_ACT_OK)
		if tcpMark != 0 || udpMark != 1<<16 {
			t.Fatalf("inconsistent grant during replacement: TCP mark %#x, UDP mark %#x", tcpMark, udpMark)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			f.selectRows(t, []ServiceFrontend{})
			if mark := f.slotMark(t, datagram, netlink.TC_ACT_OK); mark != 0 {
				t.Fatalf("withdrawn UDP grant retained mark %#x", mark)
			}
			return
		default:
		}
	}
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
