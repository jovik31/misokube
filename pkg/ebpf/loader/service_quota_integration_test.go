//go:build misokube_test_bpffs

package loader

import (
	"encoding/binary"
	"errors"
	"net/netip"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Call only while the fixture is quiescent. A live status read can
// legitimately sample the tenant and node counters at different times.
func checkNodeQuota(t *testing.T, m map[string]*ebpf.Map) {
	t.Helper()
	var s serviceStatus
	if err := s.readQuotas(m["tc_svc_quota"]); err != nil {
		t.Fatal(err)
	}
	var flows, reservations uint64
	for name, usage := range s.TenantQuotas {
		if name == "" {
			t.Fatal("aggregate counter exposed as an empty tenant")
		}
		flows += usage.serviceTenantUsage.Flows
		reservations += usage.serviceTenantUsage.Reservations
	}
	if n := s.NodeQuota; n.serviceTenantUsage.Flows != flows || n.serviceTenantUsage.Reservations != reservations ||
		n.serviceTenantLimits.Flows != serviceNodeFlowLimit || n.serviceTenantLimits.Reservations != serviceNodeReservationLimit {
		t.Fatalf("unexpected node totals: %+v, want %d flows, %d reservations", n, flows, reservations)
	}
}

func checkServiceQuota(t *testing.T, coll *ebpf.Collection) {
	m := coll.Maps
	host := newNativeFlow(t, coll, 42000, unix.IPPROTO_TCP)
	// The same external client connects to two registered NodePorts. Charge
	// the verified backend's tenant independently on each path.
	edge := func(tenant, ip string, port uint16, index uint32) statusTuple {
		t.Helper()
		target := ServiceTarget{IP: netip.MustParseAddr(ip), Port: 8443, IfIndex: index}
		id, _ := tcFirewallTenantConstants(tenant)
		putDirectValue(t, m["tc_podIDs"], addressWord(target.IP), tcPodIDValue{Tenant: id, VethIfindex: index})
		host.snapshot.Frontends = append(host.snapshot.Frontends, ServiceFrontend{
			Path: ServiceNodePort, VIP: host.snapshot.NodeIP, Port: port, Protocol: unix.IPPROTO_TCP,
			Generation: 1, Count: 1, Targets: []ServiceTarget{target},
		})
		return statusTuple{Src: [4]byte{198, 51, 100, 8}, Dst: host.snapshot.NodeIP.As4(),
			Sport: 42001, Dport: port, Proto: unix.IPPROTO_TCP}
	}
	blue := edge("blue", "10.244.1.40", 30123, 40)
	red := edge("red", "10.244.1.41", 30124, 41)
	host.publish()
	limits := serviceTenantLimits{Flows: 1, Reservations: 2}
	putDirectValue(t, m["tc_svc_limits"], 0, limits)

	usage := func(tenant string, flows, reservations, flowDrops, reservationDrops uint64) {
		t.Helper()
		id, _ := tcFirewallTenantConstants(tenant)
		want := serviceTenantUsage{Flows: flows, Reservations: reservations, FlowDrops: flowDrops, ReservationDrops: reservationDrops}
		var got serviceTenantUsage
		if err := m["tc_svc_quota"].Lookup(id, &got); err != nil || got != want {
			t.Fatalf("%s usage %+v (%v), want %+v", tenant, got, err, want)
		}
		checkNodeQuota(t, m)
	}
	packet := func(key statusTuple, seq uint32) []byte {
		data := make([]byte, 14+20+20)
		data[12], data[14], data[17], data[22], data[23] = 8, 0x45, 40, 64, key.Proto
		copy(data[26:30], key.Src[:])
		copy(data[30:34], key.Dst[:])
		binary.BigEndian.PutUint16(data[34:], key.Sport)
		binary.BigEndian.PutUint16(data[36:], key.Dport)
		binary.BigEndian.PutUint32(data[38:], seq)
		data[46], data[47] = 0x50, tcpSYN
		return data
	}
	syn := func(key statusTuple, seq uint32, want netlink.TcAct) statusTuple {
		t.Helper()
		action, out, err := coll.Programs["tc_edge_ingress"].Test(packet(key, seq))
		if err != nil || netlink.TcAct(action) != want || len(out) < 38 {
			t.Fatalf("edge %+v SYN %d: got %s (%v), want %s", key, seq, netlink.TcAct(action), err, want)
		}
		return statusTuple{Src: [4]byte(out[30:34]), Dst: [4]byte(out[26:30]), Proto: out[23],
			Sport: binary.BigEndian.Uint16(out[36:]), Dport: binary.BigEndian.Uint16(out[34:])}
	}
	collect := func() {
		t.Helper()
		if err := runServiceCollector(coll.Programs["tc_svc_gc"]); err != nil {
			t.Fatal(err)
		}
	}
	release := func(reply statusTuple) {
		t.Helper()
		var hold serviceReservation
		if err := m["tc_svc_ports"].Lookup(reply, &hold); err != nil || hold.Release == 0 {
			t.Fatalf("missing quiet period for %+v: %+v (%v)", reply, hold, err)
		}
		hold.Release = 1
		if err := m["tc_svc_ports"].Put(reply, hold); err != nil {
			t.Fatal(err)
		}
		collect()
		for _, name := range []string{"tc_svc_ports", "tc_svc_rev", "tc_svc_charge"} {
			if data, err := m[name].LookupBytes(reply); err != nil || data != nil {
				t.Fatalf("release of %+v left %s entry %x (%v)", reply, name, data, err)
			}
		}
	}

	first := syn(blue, 1000, netlink.TC_ACT_REDIRECT)
	another := blue
	another.Sport++
	// Physical port pressure can defeat an admission even when the
	// tenant has room. Roll back both new and transferred charges.
	putDirectValue(t, m["tc_svc_limits"], 0, serviceTenantLimits{Flows: 2, Reservations: 2})
	filler := first
	for port := uint16(10000); port < 30000; port++ {
		if port == first.Dport {
			continue
		}
		filler.Dport = port
		if err := m["tc_svc_ports"].Update(filler, serviceReservation{Release: 1}, ebpf.UpdateNoExist); err != nil {
			t.Fatal(err)
		}
	}
	syn(another, 1000, netlink.TC_ACT_SHOT)
	syn(blue, 2000, netlink.TC_ACT_SHOT)
	usage("blue", 1, 1, 0, 0)
	if syn(blue, 1000, netlink.TC_ACT_REDIRECT) != first {
		t.Fatal("port pressure displaced an admitted connection")
	}
	collect()
	putDirectValue(t, m["tc_svc_limits"], 0, limits)
	syn(another, 1000, netlink.TC_ACT_SHOT)
	usage("blue", 1, 1, 1, 0)
	redReply := syn(red, 1000, netlink.TC_ACT_REDIRECT)
	usage("red", 1, 1, 0, 0)
	var charge serviceCharge
	if err := m["tc_svc_charge"].Lookup(reverseTuple(host.handshake()), &charge); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("host traffic consumed tenant capacity: %v", err)
	}

	// Replacement transfers the flow slot while the old reply remains
	// reserved. A third generation cannot displace the second one.
	second := syn(blue, 2000, netlink.TC_ACT_REDIRECT)
	if first == second {
		t.Fatal("replacement reused the old reply tuple")
	}
	if data, err := m["tc_svc_rev"].LookupBytes(first); err != nil || data != nil {
		t.Fatalf("superseded entry remained in the reverse LRU: %x (%v)", data, err)
	}
	usage("blue", 1, 2, 1, 0)
	syn(blue, 3000, netlink.TC_ACT_SHOT)
	if syn(blue, 2000, netlink.TC_ACT_REDIRECT) != second {
		t.Fatal("failed replacement lost the live flow")
	}
	usage("blue", 1, 2, 1, 1)

	// Model an upgrade with one pre-quota flow. Restore its owner while
	// preserving the other tenant's retired reservation and drop counters.
	if err := m["tc_svc_charge"].Delete(redReply); err != nil {
		t.Fatal(err)
	}
	if err := restoreServiceQuotas(m); err != nil {
		t.Fatal(err)
	}
	putDirectValue(t, m["tc_svc_limits"], 0, limits)
	usage("blue", 1, 2, 1, 1)
	usage("red", 1, 1, 0, 0)

	// Losing the forward LRU entry frees a flow on collection. The two
	// reservations still block admission, which must roll back its flow.
	if err := m["tc_svc_fwd"].Delete(blue); err != nil {
		t.Fatal(err)
	}
	collect()
	usage("blue", 0, 2, 1, 1)
	syn(another, 4000, netlink.TC_ACT_SHOT)
	usage("blue", 0, 2, 1, 2)
	if syn(red, 1000, netlink.TC_ACT_REDIRECT) != redReply {
		t.Fatal("blue pressure interrupted red")
	}
	release(first)
	usage("blue", 0, 1, 1, 2)
	third := syn(another, 4000, netlink.TC_ACT_REDIRECT)
	usage("blue", 1, 2, 1, 2)

	// Losing the reverse LRU entry and then the port pin must still
	// allow the collector to return both charges after recovery.
	if err := m["tc_svc_rev"].Delete(redReply); err != nil {
		t.Fatal(err)
	}
	if err := m["tc_svc_ports"].Delete(redReply); err != nil {
		t.Fatal(err)
	}
	if err := restoreServiceQuotas(m); err != nil {
		t.Fatal(err)
	}
	putDirectValue(t, m["tc_svc_limits"], 0, limits)
	collect()
	if data, err := m["tc_svc_fwd"].LookupBytes(red); err != nil || data != nil {
		t.Fatalf("lost reverse mapping left an uncharged forward entry: %x (%v)", data, err)
	}
	usage("red", 0, 1, 0, 0)
	release(redReply)
	usage("red", 0, 0, 0, 0)
	release(second)
	usage("blue", 1, 1, 1, 2)

	// Reassign the same NodePort and client tuple to red. The retired
	// reservation must still be released from blue's account.
	host.snapshot.Frontends[1].Generation++
	host.snapshot.Frontends[1].Targets = host.snapshot.Frontends[2].Targets
	host.publish()
	redTakeover := syn(another, 5000, netlink.TC_ACT_REDIRECT)
	usage("blue", 0, 1, 1, 2)
	usage("red", 1, 1, 0, 0)
	collect()
	release(third)
	usage("blue", 0, 0, 1, 2)
	usage("red", 1, 1, 0, 0)

	// All of these clients share a single new account. Race initial
	// creation and admissions on distinct original tuples.
	const requests, budget = 64, 8
	burst := edge("burst", "10.244.1.42", 30125, 42)
	host.publish()
	putDirectValue(t, m["tc_svc_limits"], 0, serviceTenantLimits{Flows: budget, Reservations: budget * 2})
	start := make(chan struct{})
	type result struct {
		action netlink.TcAct
		err    error
	}
	results := make(chan result, requests)
	for i := range requests {
		key := burst
		key.Sport += uint16(i)
		go func() {
			<-start
			action, _, err := coll.Programs["tc_edge_ingress"].Test(packet(key, 123))
			results <- result{netlink.TcAct(action), err}
		}()
	}
	close(start)
	admitted := 0
	for range requests {
		r := <-results
		if r.err != nil || (r.action != netlink.TC_ACT_REDIRECT && r.action != netlink.TC_ACT_SHOT) {
			t.Errorf("burst failed: %s (%v)", r.action, r.err)
		}
		if r.action == netlink.TC_ACT_REDIRECT {
			admitted++
		}
	}
	if admitted != budget {
		t.Fatalf("admitted %d concurrent connections, want %d", admitted, budget)
	}
	usage("burst", budget, budget, requests-budget, 0)
	// Lower limits apply only at admission. Existing mappings and
	// pressure counters must survive a fenced agent restart.
	prior := configuredTenantLimits.Load()
	t.Cleanup(func() { configuredTenantLimits.Store(prior) })
	if err := SetServiceTenantLimits(1, 2); err != nil {
		t.Fatal(err)
	}
	if err := restoreServiceQuotas(m); err != nil {
		t.Fatal(err)
	}
	burst.Sport += requests
	syn(burst, 5000, netlink.TC_ACT_SHOT)
	var status serviceStatus
	if err := status.readLimits(m["tc_svc_limits"]); err != nil {
		t.Fatal(err)
	}
	if err := status.readQuotas(m["tc_svc_quota"]); err != nil {
		t.Fatal(err)
	}
	q := status.TenantQuotas["burst"]
	if q.serviceTenantLimits != limits || q.serviceTenantUsage != (serviceTenantUsage{
		Flows: budget, Reservations: budget, FlowDrops: requests - budget + 1,
	}) {
		t.Fatalf("unexpected tenant diagnostics after lowering limits: %+v", q)
	}
	if _, ok := status.TenantQuotas["blue"]; ok {
		t.Fatal("empty account survived startup")
	}

	// A pre-quota mapping whose Pod identity has not recovered cannot
	// resume without admission. Its old port must still drain normally.
	if err := m["tc_svc_charge"].Delete(redTakeover); err != nil {
		t.Fatal(err)
	}
	if err := m["tc_podIDs"].Delete(redTakeover.Src); err != nil {
		t.Fatal(err)
	}
	if err := restoreServiceQuotas(m); err != nil {
		t.Fatal(err)
	}
	if data, err := m["tc_svc_fwd"].LookupBytes(another); err != nil || data != nil {
		t.Fatalf("unowned mapping survived startup: %x (%v)", data, err)
	}
	collect()
	release(redTakeover)
	t.Run("infrastructure", func(t *testing.T) { checkInfrastructureQuota(t, coll) })
}
