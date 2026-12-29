//go:build misokube_test_bpffs

package loader

import (
	"net"
	"os"
	"strings"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
)

// Both socket and packet tests use Service-aware programs with private maps.
type directProgram struct {
	program                 *ebpf.Program
	pods, identities, stats *ebpf.Map
	selectors, dns, peers   *ebpf.Map
	affinity                *ebpf.Map
	source, dest            tcPodIDValue
	identity                directIdentity
}

func loadDirectProgram(t testing.TB, hook, tenant string) *directProgram {
	t.Helper()
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("requires isolated eBPF integration container")
	}
	f := &directProgram{}
	const remote = ^uint32(0)
	var outer *ebpf.Map
	switch hook {
	case "pod":
		var pod tcFirewallServiceObjects
		if err := loadTcFirewallObjectsWithTenant(&pod, nil, tenant, true); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = pod.Close() })
		f.program, f.pods, outer = pod.TcFirewallIngress, pod.TcPodIDs, pod.TcDirectIds
		f.stats = pod.TcStats
		f.selectors = pod.TcSvcSelect
		f.affinity = pod.TcSvcAffinity
		// BPF_PROG_TEST_RUN supplies loopback (ifindex 1) by default.
		f.source.VethIfindex, f.dest.VethIfindex = 1, remote
	case "vxlan":
		var node nodeRouterServiceObjects
		if err := loadPreparedNodeRouterObjects(&node, nil, true); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = node.Close() })
		f.program, f.pods, outer = node.TcNodeIngress, node.TcPodIDs, node.TcDirectIds
		f.stats = node.TcStats
		f.selectors, f.dns, f.peers = node.TcSvcSelect, node.TcDnsBackends, node.TcPeerVteps
		f.source.VethIfindex, f.dest.VethIfindex = remote, 2
	default:
		t.Fatal("unknown hook", hook)
	}
	inner, err := ebpf.NewMap(directIdentitiesSpec().InnerMap)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inner.Close() })
	if err := outer.Put(uint32(0), inner); err != nil {
		t.Fatal(err)
	}
	f.identities = inner
	f.identity.Tenant, _ = tcFirewallTenantConstants(tenant)
	f.identity.Expires = ^uint64(0)
	f.source.Tenant, f.dest.Tenant = f.identity.Tenant, f.identity.Tenant
	return f
}

type directFixture struct {
	*directProgram
	packet   []byte
	src, dst uint32
}

func newDirectFixture(t testing.TB, hook, tenant string) *directFixture {
	t.Helper()
	f := &directFixture{directProgram: loadDirectProgram(t, hook, tenant)}
	f.packet = make([]byte, 14+20+20)
	f.packet[12], f.packet[14], f.packet[17], f.packet[22], f.packet[23] = 8, 0x45, 40, 64, 6
	src, dst := net.IPv4(10, 244, 1, 7).To4(), net.IPv4(10, 244, 2, 8).To4()
	copy(f.packet[26:30], src)
	copy(f.packet[30:34], dst)
	f.packet[35], f.packet[37], f.packet[46], f.packet[47] = 80, 81, 0x50, 2
	f.src, f.dst = ipToU32(src), ipToU32(dst)
	putDirectValue(t, f.pods, f.src, f.source)
	putDirectValue(t, f.pods, f.dst, f.dest)
	putDirectValue(t, f.identities, f.src, f.identity)
	putDirectValue(t, f.identities, f.dst, f.identity)
	f.check(t, netlink.TC_ACT_OK)
	return f
}

func putDirectValue(t testing.TB, m *ebpf.Map, key uint32, value any) {
	t.Helper()
	if err := m.Put(key, value); err != nil {
		t.Fatal(err)
	}
}

func (f *directFixture) check(t testing.TB, want netlink.TcAct) {
	t.Helper()
	got, _, err := f.program.Test(f.packet)
	if err != nil || netlink.TcAct(got) != want {
		t.Fatalf("got %s, error %v, want %s", netlink.TcAct(got), err, want)
	}
}

func TestIntegrationDirectForwarding(t *testing.T) {
	// Run alongside the other Service-aware programs in the isolated
	// conntrack-kfunc test container.
	t.Run("service-slots", checkServiceSlots)
	t.Run("client-ip", checkClientAffinity)
	t.Run("host-dns", checkHostDNS)
	for _, hook := range []string{"pod", "vxlan"} {
		t.Run(hook, func(t *testing.T) {
			f := newDirectFixture(t, hook, strings.Repeat("a", 63))
			// Different names sharing a prefix, including the last valid byte.
			for i := range 63 {
				other := f.dest
				other.Tenant[i] = 'b'
				putDirectValue(t, f.pods, f.dst, other)
				f.check(t, netlink.TC_ACT_SHOT)
			}
			putDirectValue(t, f.pods, f.dst, f.dest)
			wrongInput := f.source
			wrongInput.VethIfindex = 3
			putDirectValue(t, f.pods, f.src, wrongInput)
			f.check(t, netlink.TC_ACT_SHOT)
			putDirectValue(t, f.pods, f.src, f.source)
			for _, key := range []uint32{f.src, f.dst} {
				expired := f.identity
				expired.Expires = 0
				changed := f.identity
				changed.Tenant[62] = 0
				for _, invalid := range []directIdentity{expired, changed} {
					putDirectValue(t, f.identities, key, invalid)
					f.check(t, netlink.TC_ACT_SHOT)
				}
				if err := f.identities.Delete(key); err != nil {
					t.Fatal(err)
				}
				f.check(t, netlink.TC_ACT_SHOT)
				putDirectValue(t, f.identities, key, f.identity)
				f.check(t, netlink.TC_ACT_OK)
			}
			// A mismatched byte after a NUL must not alias a canonical name.
			short := newDirectFixture(t, hook, "a")
			for i := 1; i < len(short.identity.Tenant); i++ {
				dirty := short.identity
				dirty.Tenant[i] = 'b'
				putDirectValue(t, short.identities, short.src, dirty)
				short.check(t, netlink.TC_ACT_SHOT)
			}
		})
	}
}
