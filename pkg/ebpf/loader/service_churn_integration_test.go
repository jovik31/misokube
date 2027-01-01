//go:build misokube_test_bpffs

package loader

import (
	"errors"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

type churnFlow struct {
	nativeFlowTest
	wire statusTuple
}

// Close both halves, reset, or leave UDP idle. Advance only the timestamp
// so the kernel collector must retire the real connection and its charge.
func (c *churnFlow) expire() {
	c.t.Helper()
	state, idle := "", 2*time.Minute
	if c.key.Proto == unix.IPPROTO_TCP {
		if c.key.Sport%2 == 0 {
			c.expect(c.key, c.wire, tcpRST|tcpACK)
			state, idle = "reset", 5*time.Second
		} else {
			c.expect(c.key, c.wire, tcpFIN|tcpACK)
			c.expect(reverseTuple(c.wire), reverseTuple(c.key), tcpFIN|tcpACK)
			c.expect(c.key, c.wire, tcpACK)
			state, idle = "closing", 30*time.Second
		}
	}
	forward := c.coll.Maps["tc_svc_fwd"]
	var flow statusFlow
	if err := forward.Lookup(c.key, &flow); err != nil || flow.tcpState() != state || flow.Wire != c.wire {
		c.t.Fatalf("expected %q flow for %+v, got %+v (%v)", state, c.key, flow, err)
	}
	// On a freshly booted worker zero forces retirement.
	flow.Seen = uint64(max(time.Duration(flow.Seen)-idle, 0))
	if err := forward.Put(c.key, flow); err != nil {
		c.t.Fatal(err)
	}
}

func TestIntegrationNativeConnectionChurn(t *testing.T) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("requires isolated test container")
	}
	// Private maps allow exact reconciliation down to zero after the last
	// cycle, independent of which other integration tests run first.
	spec, err := loadHostNative()
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range spec.Maps {
		entry.Pinning = ebpf.PinNone
	}
	host, err := ebpf.NewCollection(spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(host.Close)
	m := host.Maps
	const cycles, burst, background = 12, 128, 32
	limits := serviceTenantLimits{Flows: burst + 1, Reservations: 2*burst + 1}
	putDirectValue(t, m["tc_svc_limits"], 0, limits)
	putDirectValue(t, m["tc_svc_lease"], 0, ^uint64(0))

	type tenant struct {
		id   [64]byte
		keep churnFlow
		want serviceTenantUsage
	}
	var tenants [3]tenant
	base := nativeFixture()
	policy := nativeFlowTest{t: t, coll: host, snapshot: ServiceSnapshot{
		CIDR: base.CIDR, NodeIP: base.NodeIP, VTEP: base.VTEP,
	}}
	s := &policy.snapshot
	for i, name := range []string{"red", "green", "blue"} {
		a := &tenants[i]
		a.id, _ = tcFirewallTenantConstants(name)
		group := uint32(i + 1)
		client := netip.AddrFrom4([4]byte{10, 244, byte(group), 2})
		backend := netip.AddrFrom4([4]byte{10, 244, byte(group), 3})
		vip := netip.AddrFrom4([4]byte{10, 96, 0, byte(group)})
		for _, ip := range []netip.Addr{client, backend} {
			putDirectValue(t, m["tc_podIDs"], addressWord(ip), tcPodIDValue{Tenant: a.id, VethIfindex: 1})
		}
		s.Sources = append(s.Sources, ServiceSource{IP: client, IfIndex: 1, Tenant: name})
		s.Members = append(s.Members, ServiceMember{IP: client, IfIndex: 1, Group: group})
		s.VIPs = append(s.VIPs, ServiceVIP{IP: vip, Tenant: name})
		tcp := ServiceFrontend{Path: ServicePod, VIP: vip, Protocol: unix.IPPROTO_TCP, Port: 443,
			Group: group, Generation: 1, Count: 1, Targets: []ServiceTarget{{IP: backend, Port: 8443, IfIndex: 1}}}
		udp := tcp
		udp.Protocol = unix.IPPROTO_UDP
		s.Frontends = append(s.Frontends, tcp, udp)
		a.keep.nativeFlowTest = nativeFlowTest{
			t: t, coll: host, ingress: loadTenantIngress(t, host, a.id), success: netlink.TC_ACT_REDIRECT,
			snapshot: ServiceSnapshot{Frontends: []ServiceFrontend{tcp, udp}},
			key:      statusTuple{Src: client.As4(), Dst: vip.As4(), Sport: 45000, Dport: tcp.Port, Proto: tcp.Protocol},
		}
	}
	policy.publish()
	for i := range tenants {
		a := &tenants[i]
		a.keep.wire = a.keep.handshake()
		a.want = serviceTenantUsage{Flows: 1, Reservations: 1}
	}

	check := func() {
		t.Helper()
		for i := range tenants {
			a := &tenants[i]
			var got serviceTenantUsage
			if err := m["tc_svc_quota"].Lookup(a.id, &got); err != nil || got != a.want {
				t.Fatalf("tenant %d usage %+v (%v), want %+v", i, got, err, a.want)
			}
			if a.want.Flows != 0 {
				c := &a.keep
				c.expect(c.key, c.wire, tcpACK)
				c.expect(reverseTuple(c.wire), reverseTuple(c.key), tcpACK)
			}
		}
		checkNodeQuota(t, m)
	}
	collect := func() {
		t.Helper()
		if err := runServiceCollector(host.Programs["tc_svc_gc"]); err != nil {
			t.Fatal(err)
		}
	}
	release := func(held []statusTuple) {
		t.Helper()
		for _, reply := range held {
			var hold serviceReservation
			if err := m["tc_svc_ports"].Lookup(reply, &hold); err != nil || hold.Release == 0 {
				t.Fatalf("missing quiet period for %+v: %+v (%v)", reply, hold, err)
			}
			hold.Release = 1
			if err := m["tc_svc_ports"].Put(reply, hold); err != nil {
				t.Fatal(err)
			}
		}
		collect()
	}

	// Rotate the overloaded tenant. The same source ports are reused
	// across tenants and again while the first wave's replies are held.
	for cycle := range cycles {
		t.Logf("cycle %d/%d", cycle+1, cycles)
		busy := &tenants[cycle%3]
		peer := &tenants[(cycle+1)%3]
		quiet := &tenants[(cycle+2)%3]
		held := make([]statusTuple, 0, 2*(burst+background))
		for wave := range 2 {
			batch := make([]churnFlow, 0, burst+background)
			for i := range burst {
				c := busy.keep
				c.key.Sport += uint16(i + 1)
				c.clientSeq += uint32(2*cycle+wave) * 10000
				c.wire = c.handshake()
				batch = append(batch, c)
			}
			busy.want.Flows += burst
			busy.want.Reservations += burst
			probe := busy.keep.key
			probe.Sport += burst + 1
			busy.keep.drop(probe, tcpSYN)
			busy.want.FlowDrops++

			// A second tenant still opens flows under pressure. A third
			// with capacity cannot use the busy tenant's VIP or identity.
			for i := range background {
				c := peer.keep
				c.key.Proto, c.key.Sport = unix.IPPROTO_UDP, c.key.Sport+uint16(i+1)
				c.wire = c.request(0)
				c.expect(reverseTuple(c.wire), reverseTuple(c.key), 0)
				batch = append(batch, c)
			}
			peer.want.Flows += background
			peer.want.Reservations += background
			probe.Src = quiet.keep.key.Src
			quiet.keep.drop(probe, tcpSYN)
			quiet.keep.drop(reverseTuple(busy.keep.wire), tcpACK)
			// Replay the first wave's replies after the same clients have
			// reconnected, while all of the new translations are active.
			for i, reply := range held {
				batch[i].drop(reply, tcpACK)
			}
			check()

			for i := range batch {
				batch[i].expire()
			}
			collect()
			busy.want.Flows -= burst
			peer.want.Flows -= background
			for i := range batch {
				c := &batch[i]
				reply := reverseTuple(c.wire)
				c.drop(reply, tcpACK)
				held = append(held, reply)
			}
			check()
		}
		// All transient flows have gone, but their quiet periods alone
		// must prevent another admission until the next collection.
		probe := busy.keep.key
		probe.Sport++
		busy.keep.drop(probe, tcpSYN)
		busy.want.ReservationDrops++
		check()
		release(held)
		busy.want.Reservations -= 2 * burst
		peer.want.Reservations -= 2 * background
		check()
	}

	var last []statusTuple
	for i := range tenants {
		a := &tenants[i]
		a.keep.expire()
		last = append(last, reverseTuple(a.keep.wire))
		a.want.Flows, a.want.Reservations = 0, 0
	}
	collect()
	release(last)
	check()
	for _, name := range []string{"tc_svc_fwd", "tc_svc_rev", "tc_svc_ports", "tc_svc_charge"} {
		var key statusTuple
		if err := m[name].NextKey(nil, &key); !errors.Is(err, ebpf.ErrKeyNotExist) {
			t.Fatalf("%s still holds %+v after drain (%v)", name, key, err)
		}
	}
	status := serviceStatus{Counters: map[string]uint64{}}
	if err := status.readLifecycle(m["tc_svc_life"]); err != nil {
		t.Fatal(err)
	}
	if err := status.readCounters(m["tc_svc_stats"]); err != nil {
		t.Fatal(err)
	}
	const total = uint64(cycles*2*(burst+background) + len(tenants))
	for name, want := range map[string]uint64{
		"flow_created": total, "flow_expired": total, "port_released": total,
		"drop_tenant_mismatch": 2 * cycles, "drop_interface": 2 * cycles,
		"drop_reply": 3 * cycles * (burst + background),
	} {
		if got := status.Counters[name]; got != want {
			t.Fatalf("%s = %d, want %d", name, got, want)
		}
	}
}
