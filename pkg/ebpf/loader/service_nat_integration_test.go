//go:build misokube_test_bpffs

package loader

import (
	"encoding/binary"
	"os"
	"testing"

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
			}
		})
	}
}

// Use a host-local listener to exercise both directions on loopback.
// Inject a missing map entry directly to model independent LRU eviction.
func checkNativeFlowLifetime(t *testing.T, coll *ebpf.Collection) {
	s := nativeFixture()
	frontend := s.Frontends[1]
	frontend.Port, frontend.Protocol = 443, unix.IPPROTO_TCP
	frontend.Targets = []ServiceTarget{{IP: s.NodeIP, Port: 6443}}
	s.Frontends = []ServiceFrontend{frontend}
	publish := func() {
		t.Helper()
		rows, err := nativeRows(s)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := publishServiceSelectors(coll.Maps[serviceSelectorsName], rows); err != nil {
			t.Fatal(err)
		}
	}
	publish()
	lease := coll.Maps["tc_svc_lease"]
	key := statusTuple{Src: s.NodeIP.As4(), Dst: frontend.VIP.As4(), Sport: 40321, Dport: 443, Proto: unix.IPPROTO_TCP}
	run := func(p statusTuple, flags byte, want netlink.TcAct) statusTuple {
		t.Helper()
		data := make([]byte, 14+20+20)
		data[12], data[14], data[17], data[22], data[23] = 8, 0x45, 40, 64, p.Proto
		copy(data[26:30], p.Src[:])
		copy(data[30:34], p.Dst[:])
		binary.BigEndian.PutUint16(data[34:], p.Sport)
		binary.BigEndian.PutUint16(data[36:], p.Dport)
		data[46], data[47] = 0x50, flags
		action, out, err := coll.Programs["tc_host_ingress"].Test(data)
		if err != nil || netlink.TcAct(action) != want || len(out) < 38 {
			t.Fatalf("packet %+v flags %#x: got %s (%v), want %s", p, flags, netlink.TcAct(action), err, want)
		}
		return statusTuple{Src: [4]byte(out[26:30]), Dst: [4]byte(out[30:34]),
			Sport: binary.BigEndian.Uint16(out[34:]), Dport: binary.BigEndian.Uint16(out[36:]), Proto: out[23]}
	}
	const syn, ack = 2, 16
	run(key, syn, netlink.TC_ACT_SHOT)
	putDirectValue(t, lease, 0, ^uint64(0))
	run(key, ack, netlink.TC_ACT_SHOT)
	wire := run(key, syn, netlink.TC_ACT_OK)
	if wire.Dst != key.Src || wire.Dport != 6443 || wire.Sport < 10000 || wire.Sport >= 30000 ||
		run(key, ack, netlink.TC_ACT_OK) != wire {
		t.Fatalf("unexpected translation %+v", wire)
	}
	reverse := func(p statusTuple) statusTuple {
		p.Src, p.Dst, p.Sport, p.Dport = p.Dst, p.Src, p.Dport, p.Sport
		return p
	}
	reply := reverse(wire)
	if got := run(reply, syn|ack, netlink.TC_ACT_OK); got != reverse(key) {
		t.Fatalf("unexpected reverse NAT %+v", got)
	}
	putDirectValue(t, lease, 0, uint64(0))
	run(key, ack, netlink.TC_ACT_SHOT)
	run(reply, ack, netlink.TC_ACT_SHOT)
	putDirectValue(t, lease, 0, ^uint64(0))
	s.Frontends[0].Generation++
	publish()
	run(key, ack, netlink.TC_ACT_SHOT)
	run(reply, ack, netlink.TC_ACT_SHOT)
	if err := coll.Maps["tc_svc_fwd"].Delete(key); err != nil {
		t.Fatal(err)
	}
	run(key, ack, netlink.TC_ACT_SHOT)
	run(reply, ack, netlink.TC_ACT_SHOT)
	run(key, syn, netlink.TC_ACT_OK)
}
