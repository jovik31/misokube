//go:build misokube_test_bpffs

package loader

import (
	"encoding/binary"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Exercise all native hooks against the kernel verifier without conntrack
// kfuncs, an nftables binary or pre-existing pins.
func TestIntegrationNativePrograms(t *testing.T) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("requires isolated test container")
	}
	for name, load := range map[string]func() (*ebpf.CollectionSpec, error){
		"pod": loadTcNative, "tunnel": loadNodeNative, "host": loadHostNative,
	} {
		t.Run(name, func(t *testing.T) {
			spec, err := load()
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range spec.Maps {
				m.Pinning = ebpf.PinNone
			}
			coll, err := ebpf.NewCollection(spec)
			if err != nil {
				t.Fatalf("%+v", err)
			}
			defer coll.Close()
			if name == "host" {
				t.Run("flow-lifetime", func(t *testing.T) { checkNativeFlowLifetime(t, coll) })
				t.Run("tenant-quota", func(t *testing.T) { checkServiceQuota(t, coll) })
				t.Run("masquerade", func(t *testing.T) { checkNativeMasquerade(t, coll) })
			}
		})
	}
}

const (
	tcpFIN = 0x01
	tcpSYN = 0x02
	tcpRST = 0x04
	tcpACK = 0x10
)

// Use a host-local listener to exercise both directions on loopback. Each
// subtest has a distinct client port and reuses it across every reconnect.
func checkNativeFlowLifetime(t *testing.T, coll *ebpf.Collection) {
	t.Run("idle", func(t *testing.T) { checkServiceExpiry(t, coll) })
	t.Run("collection", func(t *testing.T) { checkFlowCollection(t, coll) })
	t.Run("port-pressure", func(t *testing.T) { checkPortPressure(t, coll) })
	t.Run("writer-busy", func(t *testing.T) {
		f := newNativeFlow(t, coll, 40503, unix.IPPROTO_TCP)
		wire := f.handshake()
		// Hold the same stripe as svc_try_lock to model a writer being
		// preempted by a second opener and the collector.
		h := binary.NativeEndian.Uint32(f.key.Src[:]) ^ binary.NativeEndian.Uint32(f.key.Dst[:]) ^
			uint32(f.key.Sport)<<16 ^ uint32(f.key.Dport) ^ uint32(f.key.Proto)
		stripe := (h * 2654435761) >> 18
		busy := coll.Maps["tc_svc_busy"]
		putDirectValue(t, busy, stripe, uint32(1))
		f.drop(f.key, tcpSYN)
		f.expect(f.key, wire, tcpACK)
		forward := coll.Maps["tc_svc_fwd"]
		var flow statusFlow
		if err := forward.Lookup(f.key, &flow); err != nil {
			t.Fatal(err)
		}
		flow.Seen = 0
		if err := forward.Put(f.key, flow); err != nil {
			t.Fatal(err)
		}
		if err := runServiceCollector(coll.Programs["tc_svc_gc"]); err != nil {
			t.Fatal(err)
		}
		if err := forward.Lookup(f.key, &flow); err != nil {
			t.Fatalf("collector deleted a busy flow: %v", err)
		}
		putDirectValue(t, busy, stripe, uint32(0))
		f.reconnect(wire)
	})
	t.Run("new-isn", func(t *testing.T) {
		f := newNativeFlow(t, coll, 40330, unix.IPPROTO_TCP)
		f.clientSeq = ^uint32(0) - 2100
		wire := f.handshake()
		prior := *f
		next := f.handshake()
		if wire == next {
			t.Fatal("fresh SYN retained the old translation")
		}
		prior.drop(reverseTuple(wire), tcpACK)
		prior.drop(f.key, tcpRST|tcpACK)
		prior.clientSeq--
		prior.drop(f.key, tcpSYN)
		// Advance the backend's cumulative ACK through sequence wrap.
		f.clientSeq += 4096
		f.expect(reverseTuple(next), reverseTuple(f.key), tcpACK)
		prior.clientSeq++
		prior.drop(f.key, tcpRST|tcpACK)
		prior.drop(f.key, tcpFIN|tcpACK)
		f.expect(f.key, next, tcpACK)
		f.expect(f.key, next, tcpFIN|tcpACK)
	})
	t.Run("lease-and-generation", func(t *testing.T) {
		f := newNativeFlow(t, coll, 40321, unix.IPPROTO_TCP)
		lease := coll.Maps["tc_svc_lease"]
		putDirectValue(t, lease, 0, uint64(0))
		f.drop(f.key, tcpSYN)
		putDirectValue(t, lease, 0, ^uint64(0))
		f.drop(f.key, tcpACK)
		wire := f.handshake()
		putDirectValue(t, lease, 0, uint64(0))
		f.drop(f.key, tcpACK)
		f.drop(reverseTuple(wire), tcpACK)
		putDirectValue(t, lease, 0, ^uint64(0))

		f.snapshot.Frontends[0].Generation++
		f.publish()
		f.drop(f.key, tcpACK)
		f.drop(reverseTuple(wire), tcpACK)
		// Leave both old entries in place. A fresh SYN must recover.
		f.reconnect(wire)
	})

	t.Run("backend-withdrawal", func(t *testing.T) {
		f := newNativeFlow(t, coll, 40329, unix.IPPROTO_TCP)
		wire := f.handshake()
		// A target port can change without a new Service allocation.
		f.snapshot.Frontends[0].Targets[0].Port++
		f.publish()
		f.drop(f.key, tcpACK)
		f.drop(reverseTuple(wire), tcpACK)
		f.reconnect(wire)
	})

	for i, missing := range []string{"tc_svc_fwd", "tc_svc_rev"} {
		t.Run("evict-"+missing, func(t *testing.T) {
			f := newNativeFlow(t, coll, uint16(40322+i), unix.IPPROTO_TCP)
			wire := f.handshake()
			key := f.key
			if missing == "tc_svc_rev" {
				key = reverseTuple(wire)
			}
			// Model independent LRU eviction. Established segments must
			// never acquire new state, even with one half still present.
			if err := coll.Maps[missing].Delete(key); err != nil {
				t.Fatal(err)
			}
			f.drop(f.key, tcpACK)
			f.drop(f.key, tcpACK|tcpSYN)
			f.drop(reverseTuple(wire), tcpACK)
			f.reconnect(wire)
		})
	}

	for i, first := range []string{"client", "server"} {
		t.Run(first+"-FIN", func(t *testing.T) {
			f := newNativeFlow(t, coll, uint16(40324+i), unix.IPPROTO_TCP)
			wire := f.handshake()
			a, b := f.key, wire
			if first == "server" {
				a, b = reverseTuple(wire), reverseTuple(f.key)
			}
			f.expect(a, b, tcpFIN|tcpACK)
			// One FIN closes only its sender. The other direction must
			// keep the translation through its own FIN and the final ACK.
			f.expect(reverseTuple(b), reverseTuple(a), tcpACK)
			f.expect(reverseTuple(b), reverseTuple(a), tcpFIN|tcpACK)
			f.expect(a, b, tcpACK)
			f.reconnect(wire)
		})
		t.Run(first+"-RST", func(t *testing.T) {
			f := newNativeFlow(t, coll, uint16(40326+i), unix.IPPROTO_TCP)
			wire := f.handshake()
			if first == "server" {
				f.expect(reverseTuple(wire), reverseTuple(f.key), tcpRST|tcpACK)
			} else {
				f.expect(f.key, wire, tcpRST|tcpACK)
			}
			f.reconnect(wire)
		})
	}

	t.Run("udp-generation", func(t *testing.T) {
		f := newNativeFlow(t, coll, 40328, unix.IPPROTO_UDP)
		wire := f.request(0)
		f.expect(f.key, wire, 0)
		f.expect(reverseTuple(wire), reverseTuple(f.key), 0)
		f.snapshot.Frontends[0].Generation++
		f.publish()
		f.drop(reverseTuple(wire), 0)
		next := f.request(0)
		if next == wire {
			t.Fatal("UDP request recycled a retired reply tuple")
		}
		f.drop(reverseTuple(wire), 0)
		f.expect(reverseTuple(next), reverseTuple(f.key), 0)
	})
}

type nativeFlowTest struct {
	t                    *testing.T
	coll                 *ebpf.Collection
	ingress              *ebpf.Program
	success              netlink.TcAct
	snapshot             ServiceSnapshot
	key                  statusTuple
	clientSeq, serverSeq uint32
}

func newNativeFlow(t *testing.T, coll *ebpf.Collection, port uint16, proto uint8) *nativeFlowTest {
	t.Helper()
	s := nativeFixture()
	frontend := s.Frontends[1]
	frontend.Protocol = proto
	frontend.Targets = []ServiceTarget{{IP: s.NodeIP, Port: 5353}}
	if proto == unix.IPPROTO_TCP {
		frontend.Port, frontend.Targets[0].Port = 443, 6443
	}
	s.Frontends = []ServiceFrontend{frontend}
	f := &nativeFlowTest{t: t, coll: coll, snapshot: s, ingress: coll.Programs["tc_host_ingress"], success: netlink.TC_ACT_OK,
		key: statusTuple{Src: s.NodeIP.As4(), Dst: frontend.VIP.As4(), Sport: port, Dport: frontend.Port, Proto: proto}}
	f.publish()
	putDirectValue(t, coll.Maps["tc_svc_lease"], 0, ^uint64(0))
	return f
}

func (f *nativeFlowTest) publish() {
	f.t.Helper()
	rows, err := nativeRows(f.snapshot)
	if err != nil {
		f.t.Fatal(err)
	}
	if _, err := publishServiceSelectors(f.coll.Maps[serviceSelectorsName], rows); err != nil {
		f.t.Fatal(err)
	}
}

func reverseTuple(p statusTuple) statusTuple {
	p.Src, p.Dst, p.Sport, p.Dport = p.Dst, p.Src, p.Dport, p.Sport
	return p
}

func (f *nativeFlowTest) run(p statusTuple, flags byte, want netlink.TcAct) statusTuple {
	f.t.Helper()
	data := make([]byte, 14+20+20)
	data[12], data[14], data[17], data[22], data[23] = 8, 0x45, 40, 64, p.Proto
	copy(data[26:30], p.Src[:])
	copy(data[30:34], p.Dst[:])
	binary.BigEndian.PutUint16(data[34:], p.Sport)
	binary.BigEndian.PutUint16(data[36:], p.Dport)
	if p.Proto == unix.IPPROTO_TCP {
		seq, ack := f.clientSeq, f.serverSeq
		if p != f.key {
			seq, ack = ack, seq
		}
		binary.BigEndian.PutUint32(data[38:], seq)
		if flags&tcpACK != 0 {
			binary.BigEndian.PutUint32(data[42:], ack)
		}
		data[46], data[47] = 0x50, flags
	} else {
		binary.BigEndian.PutUint16(data[38:], uint16(len(data)-34))
	}
	action, out, err := f.ingress.Test(data)
	if err != nil || netlink.TcAct(action) != want || len(out) < 38 {
		f.t.Fatalf("packet %+v flags %#x: got %s (%v), want %s", p, flags, netlink.TcAct(action), err, want)
	}
	return statusTuple{Src: [4]byte(out[26:30]), Dst: [4]byte(out[30:34]),
		Sport: binary.BigEndian.Uint16(out[34:]), Dport: binary.BigEndian.Uint16(out[36:]), Proto: out[23]}
}

func (f *nativeFlowTest) drop(p statusTuple, flags byte) {
	f.t.Helper()
	f.run(p, flags, netlink.TC_ACT_SHOT)
}

func (f *nativeFlowTest) expect(p, want statusTuple, flags byte) {
	f.t.Helper()
	if got := f.run(p, flags, f.success); got != want {
		f.t.Fatalf("packet %+v flags %#x translated to %+v, want %+v", p, flags, got, want)
	}
	if flags&(tcpSYN|tcpFIN) != 0 {
		if p == f.key {
			f.clientSeq++
		} else {
			f.serverSeq++
		}
	}
}

func (f *nativeFlowTest) request(flags byte) statusTuple {
	f.t.Helper()
	wire := f.run(f.key, flags, f.success)
	target := f.snapshot.Frontends[0].Targets[0]
	if wire.Src != f.key.Src || wire.Dst != target.IP.As4() || wire.Dport != target.Port ||
		wire.Proto != f.key.Proto || wire.Sport < 10000 || wire.Sport >= 30000 {
		f.t.Fatalf("unexpected translation %+v", wire)
	}
	return wire
}

func (f *nativeFlowTest) handshake() statusTuple {
	f.t.Helper()
	f.clientSeq += 1000
	f.serverSeq += 2000
	wire := f.request(tcpSYN)
	f.expect(f.key, wire, tcpSYN) // Same ISN, same translation on retransmission.
	f.expect(reverseTuple(wire), reverseTuple(f.key), tcpSYN|tcpACK)
	f.expect(f.key, wire, tcpACK)
	return wire
}

func (f *nativeFlowTest) reconnect(old statusTuple) {
	f.t.Helper()
	prior := *f // Keep the delayed packet's original sequence numbers.
	wire := f.handshake()
	if wire == old {
		f.t.Fatal("new TCP connection recycled a retired reply tuple")
	}
	prior.drop(reverseTuple(old), tcpACK)
	f.expect(reverseTuple(wire), reverseTuple(f.key), tcpACK)
	f.expect(f.key, wire, tcpACK)
}

func checkFlowCollection(t *testing.T, coll *ebpf.Collection) {
	f := newNativeFlow(t, coll, 40500, unix.IPPROTO_TCP)
	forward, reverse := coll.Maps["tc_svc_fwd"], coll.Maps["tc_svc_rev"]
	ports := coll.Maps["tc_svc_ports"]
	collect := func() {
		t.Helper()
		if err := runServiceCollector(coll.Programs["tc_svc_gc"]); err != nil {
			t.Fatal(err)
		}
	}
	lookup := func(state string) statusFlow {
		t.Helper()
		var flow statusFlow
		if err := forward.Lookup(f.key, &flow); err != nil || flow.tcpState() != state {
			t.Fatalf("want %s, have %s (%v)", state, flow.tcpState(), err)
		}
		return flow
	}
	wire := f.request(tcpSYN)
	f.clientSeq++ // SYN consumes one sequence number.
	lookup("opening")
	f.expect(reverseTuple(wire), reverseTuple(f.key), tcpSYN|tcpACK)
	lookup("active")
	f.expect(f.key, wire, tcpFIN|tcpACK)
	lookup("client-fin")
	f.expect(reverseTuple(wire), reverseTuple(f.key), tcpFIN|tcpACK)
	lookup("closing")
	collect()
	f.expect(f.key, wire, tcpACK)
	f.expect(reverseTuple(wire), reverseTuple(f.key), tcpRST|tcpACK)
	f.drop(f.key, tcpACK)
	f.drop(reverseTuple(wire), tcpACK)
	flow := lookup("reset")
	// Age a reset past its five-second lifetime without sleeping.
	if flow.Seen > uint64(6*time.Second) {
		flow.Seen -= uint64(6 * time.Second)
	} else {
		flow.Seen = 0
	}
	if err := forward.Put(f.key, flow); err != nil {
		t.Fatal(err)
	}
	collect()
	if err := forward.Lookup(f.key, &flow); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("expired forward mapping still present: %v", err)
	}
	rev := reverseTuple(wire)
	if data, err := reverse.LookupBytes(rev); err != nil || data != nil {
		t.Fatalf("expired entry still occupies the reverse LRU: %x (%v)", data, err)
	}
	f.drop(rev, tcpACK)
	var hold serviceReservation
	if err := ports.Lookup(rev, &hold); err != nil || hold.Release == 0 {
		t.Fatalf("missing quiet period after collection: %+v %v", hold, err)
	}
	f.reconnect(wire)
	// Simulate a reverse tuple pinned by a pre-reservation agent.
	live := reverseTuple(lookup("active").Wire)
	if err := ports.Delete(live); err != nil {
		t.Fatal(err)
	}
	if err := reserveExistingReplies(reverse, ports); err != nil {
		t.Fatal(err)
	}
	var adopted serviceReservation
	if err := ports.Lookup(live, &adopted); err != nil || adopted.Release != 0 {
		t.Fatalf("failed to reserve surviving tuple: %+v %v", adopted, err)
	}
	if err := ports.Lookup(rev, &adopted); err != nil || adopted != hold {
		t.Fatalf("recovery changed retiring reservation: %+v %v", adopted, err)
	}
	// Expire the quiet period. Only the retired pair may disappear.
	if err := ports.Put(rev, serviceReservation{Release: 1}); err != nil {
		t.Fatal(err)
	}
	collect()
	var owner statusTuple
	if err := reverse.Lookup(rev, &owner); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("retired reverse tuple still present: %v", err)
	}
	if err := ports.Lookup(rev, &hold); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("retired port still reserved: %v", err)
	}
	current := lookup("active")
	f.expect(f.key, current.Wire, tcpACK)
}

func checkPortPressure(t *testing.T, coll *ebpf.Collection) {
	// Saturate a dedicated backend's port range. Requests must fail closed
	// while every tuple is reserved, then recover after collection.
	f := newNativeFlow(t, coll, 40501, unix.IPPROTO_TCP)
	f.snapshot.Frontends[0].Targets[0].Port = 7443
	f.publish()
	wire := f.handshake()
	key := reverseTuple(wire)
	ports := coll.Maps["tc_svc_ports"]
	fill := func(start, end, live uint16) {
		t.Helper()
		for port := start; port < end; port++ {
			if port == live {
				continue
			}
			key.Dport = port
			if err := ports.Update(key, serviceReservation{Release: 1}, ebpf.UpdateNoExist); err != nil {
				t.Fatal(err)
			}
		}
	}
	fill(10000, 29000, wire.Sport)
	// Even exhaustion of the Pod infrastructure range must leave the
	// host fallback usable. Keep the original connection for rollback.
	fallback := *f
	fallback.key.Sport += 20
	protected := fallback.handshake()
	if protected.Sport < 29000 {
		t.Fatalf("host did not use its reserved range: %+v", protected)
	}
	fill(29000, 30000, protected.Sport)
	// A failed replacement of a live connection must leave it usable.
	retry := *f
	retry.clientSeq += 1000
	retry.drop(f.key, tcpSYN)
	f.expect(f.key, wire, tcpACK)
	f.key.Sport++
	f.drop(f.key, tcpSYN)
	var flow statusFlow
	if err := coll.Maps["tc_svc_fwd"].Lookup(f.key, &flow); !errors.Is(err, ebpf.ErrKeyNotExist) {
		t.Fatalf("failed allocation published a forward entry: %v", err)
	}
	if err := runServiceCollector(coll.Programs["tc_svc_gc"]); err != nil {
		t.Fatal(err)
	}
	f.handshake()
	f.key.Sport--
	f.expect(f.key, wire, tcpACK)
	status := serviceStatus{Counters: map[string]uint64{}}
	if err := status.readLifecycle(coll.Maps["tc_svc_life"]); err != nil {
		t.Fatal(err)
	}
	if status.Counters["port_probes_exhausted"] != 2 || status.Counters["port_released"] < 19998 {
		t.Fatalf("unexpected pressure counters: %v", status.Counters)
	}

	// Saturate the shared reservation map using unrelated wire tuples.
	// Existing connections must survive, even when no new claim fits.
	filler := statusTuple{Src: [4]byte{192, 0, 2, 90}, Dst: f.key.Src, Proto: unix.IPPROTO_UDP}
	for i := uint32(0); i <= ports.MaxEntries(); i++ {
		filler.Sport, filler.Dport = uint16(1000+i/20000), uint16(10000+i%20000)
		err := ports.Update(filler, serviceReservation{Release: 1}, ebpf.UpdateNoExist)
		if errors.Is(err, unix.E2BIG) || errors.Is(err, unix.ENOSPC) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	f.key.Sport += 5
	f.drop(f.key, tcpSYN)
	if err := status.readLifecycle(coll.Maps["tc_svc_life"]); err != nil || status.Counters["port_reservation_failed"] != 1 {
		t.Fatalf("missing reservation failure: %v (%v)", status.Counters, err)
	}
	if err := runServiceCollector(coll.Programs["tc_svc_gc"]); err != nil {
		t.Fatal(err)
	}
	f.handshake()
	f.key.Sport -= 5
	f.expect(f.key, wire, tcpACK)
}
