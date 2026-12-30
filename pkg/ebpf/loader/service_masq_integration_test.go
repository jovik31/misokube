//go:build misokube_test_bpffs

package loader

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

func checkNativeMasquerade(t *testing.T, coll *ebpf.Collection) {
	m := coll.Maps
	f := nativeFlowTest{t: t, coll: coll, snapshot: nativeFixture()}
	podCIDR := netip.MustParsePrefix("10.244.0.0/16")
	f.snapshot.PodCIDR = podCIDR
	src := &f.snapshot.Sources[0]
	src.Tenant, src.IfIndex, src.Generation, src.Legacy = "outbound", 1, 21, true
	f.snapshot.Nodes = append(f.snapshot.Nodes, src.API.Addr())
	f.publish()
	id, _ := tcFirewallTenantConstants(src.Tenant)
	client := tcPodIDValue{Tenant: id, VethIfindex: src.IfIndex}
	putDirectValue(t, m["tc_podIDs"], addressWord(src.IP), client)
	putDirectValue(t, m["tc_svc_limits"], 0, serviceTenantLimits{Flows: 1, Reservations: 6})
	putDirectValue(t, m["tc_svc_lease"], 0, ^uint64(0))

	run := func(program string, data []byte, want netlink.TcAct) []byte {
		t.Helper()
		var ctx [48]uint32
		ctx[9] = 1 // __sk_buff.ingress_ifindex in the test network namespace
		opts := ebpf.RunOptions{Data: data, DataOut: make([]byte, len(data)+64), Context: &ctx}
		got, err := coll.Programs[program].Run(&opts)
		if err != nil || netlink.TcAct(got) != want {
			t.Fatalf("%s %x: got %s (%v), want %s", program, data, netlink.TcAct(got), err, want)
		}
		return opts.DataOut
	}
	const egress, ingress = "tc_edge_egress", "tc_edge_ingress"
	udp := statusTuple{Src: src.IP.As4(), Dst: [4]byte{198, 51, 100, 19}, Sport: 43001, Dport: 53, Proto: unix.IPPROTO_UDP}
	translate := func(req statusTuple) statusTuple {
		t.Helper()
		out := run(egress, masqPacket(req, false), netlink.TC_ACT_OK)
		var flow statusFlow
		if err := m["tc_svc_fwd"].Lookup(req, &flow); err != nil ||
			flow.Path != uint32(ServiceMasquerade) || flow.ClientIf != src.IfIndex || flow.Generation != src.Generation {
			t.Fatalf("masquerade flow %+v (%v)", flow, err)
		}
		wire := req
		wire.Src, wire.Sport = f.snapshot.NodeIP.As4(), flow.Wire.Sport
		if wire.Sport < 10000 || wire.Sport >= 30000 || flow.Wire != wire || !bytes.Equal(out, masqPacket(wire, false)) {
			t.Fatalf("unexpected masquerade %+v: %x", flow, out)
		}
		reply := run(ingress, masqPacket(reverseTuple(wire), true), netlink.TC_ACT_REDIRECT)
		if !bytes.Equal(reply, masqPacket(reverseTuple(req), true)) {
			t.Fatalf("wrong reply for %+v: %x", req, reply)
		}
		return reverseTuple(wire)
	}
	denyReply := func(reply statusTuple) {
		t.Helper()
		run(ingress, masqPacket(reply, true), netlink.TC_ACT_SHOT)
	}
	request := masqPacket(udp, false)
	first := translate(udp)
	if translate(udp) != first {
		t.Fatal("duplicate UDP request lost its mapping")
	}
	// The source Pod pays for this mapping. A second flow cannot displace
	// the first, but replacing the first can transfer its single slot.
	second := udp
	second.Sport++
	run(egress, masqPacket(second, false), netlink.TC_ACT_SHOT)
	var usage serviceTenantUsage
	if err := m["tc_svc_quota"].Lookup(id, &usage); err != nil ||
		usage != (serviceTenantUsage{Flows: 1, Reservations: 1, FlowDrops: 1}) {
		t.Fatalf("unexpected outbound tenant usage %+v (%v)", usage, err)
	}
	// Even an established reply needs the current binding and a live lease.
	putDirectValue(t, m["tc_svc_lease"], 0, uint64(0))
	run(egress, request, netlink.TC_ACT_SHOT)
	denyReply(first)
	putDirectValue(t, m["tc_svc_lease"], 0, ^uint64(0))
	wrong := client
	wrong.VethIfindex++
	putDirectValue(t, m["tc_podIDs"], addressWord(src.IP), wrong)
	run(egress, request, netlink.TC_ACT_SHOT)
	denyReply(first)
	other, _ := tcFirewallTenantConstants("another")
	putDirectValue(t, m["tc_podIDs"], addressWord(src.IP), tcPodIDValue{Tenant: other, VethIfindex: src.IfIndex})
	denyReply(first)
	putDirectValue(t, m["tc_podIDs"], addressWord(src.IP), client)
	src.Legacy = false
	f.publish()
	run(egress, request, netlink.TC_ACT_SHOT)
	denyReply(first)
	src.Legacy = true
	src.Generation++
	f.publish()
	denyReply(first)
	next := translate(udp)
	denyReply(first)

	// Losing the reverse LRU cannot expose a delayed reply to the host.
	if err := m["tc_svc_rev"].Delete(next); err != nil {
		t.Fatal(err)
	}
	denyReply(next)
	current := translate(udp)
	if err := runServiceCollector(coll.Programs["tc_svc_gc"]); err != nil {
		t.Fatal(err)
	}
	for _, retired := range []statusTuple{first, next} {
		var hold serviceReservation
		if err := m["tc_svc_ports"].Lookup(retired, &hold); err != nil || hold.Release == 0 {
			t.Fatalf("missing quiet period for %+v: %+v (%v)", retired, hold, err)
		}
		denyReply(retired)
	}
	if translate(udp) != current {
		t.Fatal("collection displaced the live mapping")
	}

	// Linux owns Pod-to-Pod routing, host sources, and the node's VTEP.
	unchanged := func(p statusTuple) {
		t.Helper()
		data := masqPacket(p, false)
		if out := run(egress, data, netlink.TC_ACT_OK); !bytes.Equal(out, data) {
			t.Fatalf("unexpected masquerade for %+v: %x", p, out)
		}
	}
	internal := udp
	internal.Dst = [4]byte{10, 244, 2, 7}
	unchanged(internal)
	for _, ip := range []netip.Addr{f.snapshot.NodeIP, f.snapshot.VTEP} {
		host := udp
		host.Src = ip.As4()
		unchanged(host)
	}
	f.snapshot.PodCIDR = netip.Prefix{}
	f.publish()
	unchanged(udp)
	denyReply(current)
	f.snapshot.PodCIDR = podCIDR
	f.publish()

	// Leave room for admission so malformed traffic cannot pass this
	// test just because the tenant ran out of capacity.
	putDirectValue(t, m["tc_svc_limits"], 0, serviceTenantLimits{Flows: 4, Reservations: 8})
	for offset, value := range map[int]byte{
		14: 0x44, 17: 41, 20: 0x20, 23: unix.IPPROTO_GRE, 39: 7,
	} {
		bad := bytes.Clone(request)
		bad[offset] = value // IHL, total length, fragment, unsupported protocol, UDP length
		run(egress, bad, netlink.TC_ACT_SHOT)
	}
	vip := udp
	vip.Dst = f.snapshot.VIPs[0].IP.As4()
	run(egress, masqPacket(vip, false), netlink.TC_ACT_SHOT)
	nodePort := udp
	nodePort.Proto, nodePort.Dst, nodePort.Dport = unix.IPPROTO_TCP, src.API.Addr().As4(), 30123
	run(egress, masqPacket(nodePort, false), netlink.TC_ACT_SHOT)
	echo := udp
	echo.Proto, echo.Sport, echo.Dport = unix.IPPROTO_ICMP, 0, 0
	for offset, value := range map[int]byte{17: 27, 21: 1, 34: 3, 35: 1} {
		bad := masqPacket(echo, false)
		bad[offset] = value // truncated echo, fragment, ICMP error, invalid code
		run(egress, bad, netlink.TC_ACT_SHOT)
	}
	ping := translate(echo) // Echo identifier zero must survive the round trip.

	// Model other tenants filling the node while this tenant still has
	// room. A public TCP destination on the API port has no priority.
	quota := m["tc_svc_quota"]
	account := func(key [64]byte) serviceTenantUsage {
		t.Helper()
		var usage serviceTenantUsage
		if err := quota.Lookup(key, &usage); err != nil {
			t.Fatal(err)
		}
		return usage
	}
	node := [64]byte{}
	setNode := func(usage serviceTenantUsage) {
		t.Helper()
		if err := quota.Put(node, usage); err != nil {
			t.Fatal(err)
		}
	}
	baseline := account(id)
	ordinary := statusTuple{Src: src.IP.As4(), Dst: udp.Dst, Sport: 43004, Dport: src.API.Port(), Proto: unix.IPPROTO_TCP}
	for _, ceiling := range []serviceTenantUsage{
		{Flows: serviceNodeFlowLimit, Reservations: serviceNodeFlowLimit},
		{Flows: serviceNodeFlowLimit - 1, Reservations: serviceNodeReservationLimit},
	} {
		setNode(ceiling)
		run(egress, masqPacket(ordinary, false), netlink.TC_ACT_SHOT)
		if ceiling.Flows == serviceNodeFlowLimit {
			ceiling.FlowDrops++
		} else {
			ceiling.ReservationDrops++
		}
		if got := account(node); got != ceiling || account(id) != baseline {
			t.Fatalf("node denial leaked charges: node %+v, tenant %+v", got, account(id))
		}
	}
	// Verify the last reserved slot in both node budgets.
	maximum := serviceTenantUsage{
		Flows:        serviceNodeFlowLimit + serviceNodeInfraFlowReserve,
		Reservations: serviceNodeReservationLimit + 2*serviceNodeInfraFlowReserve,
	}
	near := maximum
	near.Flows--
	near.Reservations--
	setNode(near)

	// A restricted Pod can reach only its approved API over TCP. An API
	// change revokes both the original SYN retransmit and the late reply.
	src.Legacy = false
	f.publish()
	denyReply(ping)
	api := statusTuple{Src: src.IP.As4(), Dst: src.API.Addr().As4(), Sport: 43003, Dport: src.API.Port(), Proto: unix.IPPROTO_TCP}
	wrongPort := api
	wrongPort.Dport++
	run(egress, masqPacket(wrongPort, false), netlink.TC_ACT_SHOT)
	apiReply := translate(api)
	if got := account(node); got != maximum {
		t.Fatalf("authorized API admission: node %+v, want %+v", got, maximum)
	}
	nextAPI := api
	nextAPI.Sport++
	run(egress, masqPacket(nextAPI, false), netlink.TC_ACT_SHOT)
	maximum.FlowDrops++
	if got := account(node); got != maximum {
		t.Fatalf("node failed to cap critical traffic: %+v", got)
	}
	maximum.Flows--
	setNode(maximum)
	run(egress, masqPacket(nextAPI, false), netlink.TC_ACT_SHOT)
	maximum.ReservationDrops++
	if got := account(node); got != maximum {
		t.Fatalf("node failed to cap critical reservations: %+v", got)
	}
	if translate(api) != apiReply {
		t.Fatal("node pressure displaced the admitted API flow")
	}
	if err := restoreServiceQuotas(m); err != nil {
		t.Fatal(err)
	}
	checkNodeQuota(t, m)
	src.API = netip.AddrPort{}
	f.publish()
	run(egress, masqPacket(api, false), netlink.TC_ACT_SHOT)
	denyReply(apiReply)

	// A reply to a direct inbound datagram keeps its Pod address only
	// while the return grant belongs to this interface and remains live.
	setReturn := func(index uint32, expires uint64) {
		t.Helper()
		grant := struct {
			Expires      uint64
			IfIndex, Pad uint32
		}{Expires: expires, IfIndex: index}
		if err := m["tc_svc_return"].Put(second, grant); err != nil {
			t.Fatal(err)
		}
	}
	setReturn(src.IfIndex, ^uint64(0))
	unchanged(second)
	setReturn(src.IfIndex+1, ^uint64(0))
	run(egress, masqPacket(second, false), netlink.TC_ACT_SHOT)
	setReturn(src.IfIndex, 1)
	run(egress, masqPacket(second, false), netlink.TC_ACT_SHOT)
}

// Build the expected packet independently, including both checksums.
func masqPacket(p statusTuple, reply bool) []byte {
	data := make([]byte, 14+20+20)
	ip, l4 := data[14:34], data[34:]
	data[12], ip[0], ip[3], ip[8], ip[9] = 8, 0x45, 40, 63, p.Proto
	copy(ip[12:16], p.Src[:])
	copy(ip[16:], p.Dst[:])
	checksum := func(chunk []byte) uint16 {
		var sum uint32
		for len(chunk) > 0 {
			sum += uint32(binary.BigEndian.Uint16(chunk))
			chunk = chunk[2:]
		}
		for sum>>16 > 0 {
			sum = sum&0xffff + sum>>16
		}
		return ^uint16(sum)
	}
	put := binary.BigEndian.PutUint16
	put(ip[10:], checksum(ip))
	if p.Proto == unix.IPPROTO_ICMP {
		l4[0] = 8
		put(l4[4:], p.Sport)
		if reply {
			l4[0] = 0
			put(l4[4:], p.Dport)
		}
		put(l4[6:], 0x1234)
		copy(l4[8:], "echo payload")
		put(l4[2:], checksum(l4))
		return data
	}
	put(l4, p.Sport)
	put(l4[2:], p.Dport)
	check := 6
	if p.Proto == unix.IPPROTO_TCP {
		check = 16
		binary.BigEndian.PutUint32(l4[4:], 1000)
		l4[12], l4[13] = 0x50, tcpSYN
		if reply {
			l4[13] |= tcpACK
			binary.BigEndian.PutUint32(l4[8:], 1001)
		}
	} else {
		put(l4[4:], uint16(len(l4)))
	}
	pseudo := append([]byte{}, ip[12:]...)
	pseudo = append(pseudo, 0, p.Proto, 0, byte(len(l4)))
	csum := checksum(append(pseudo, l4...))
	if p.Proto == unix.IPPROTO_UDP && csum == 0 {
		csum = 0xffff
	}
	put(l4[check:], csum)
	return data
}
