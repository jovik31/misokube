//go:build misokube_test_bpffs

package loader

import (
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
)

// Exercise the actual Service-aware programs with private, unpinned maps.
// BPF_PROG_TEST_RUN supplies a loopback input device (ifindex 1) by default.
type directFixture struct {
	program          *ebpf.Program
	packet           []byte
	pods, identities *ebpf.Map
	src, dst         uint32
	source, dest     tcPodIDValue
	identity         directIdentity
}

func newDirectFixture(t testing.TB, hook, tenant string) *directFixture {
	t.Helper()
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("requires isolated eBPF integration container")
	}
	f := &directFixture{}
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
		f.source.VethIfindex, f.dest.VethIfindex = 1, remote
	case "vxlan":
		var node nodeRouterServiceObjects
		if err := loadPreparedNodeRouterObjects(&node, nil, true); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = node.Close() })
		f.program, f.pods, outer = node.TcNodeIngress, node.TcPodIDs, node.TcDirectIds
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
	f.packet = make([]byte, 14+20+20)
	f.packet[12], f.packet[14], f.packet[17], f.packet[22], f.packet[23] = 8, 0x45, 40, 64, 6
	src, dst := net.IPv4(10, 244, 1, 7).To4(), net.IPv4(10, 244, 2, 8).To4()
	copy(f.packet[26:30], src)
	copy(f.packet[30:34], dst)
	f.packet[35], f.packet[37], f.packet[46], f.packet[47] = 80, 81, 0x50, 2
	f.src, f.dst = ipToU32(src), ipToU32(dst)
	f.identity.Tenant, _ = tcFirewallTenantConstants(tenant)
	f.identity.Expires = ^uint64(0)
	f.source.Tenant, f.dest.Tenant = f.identity.Tenant, f.identity.Tenant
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

func BenchmarkDirectForwarding(b *testing.B) {
	for _, hook := range []string{"pod", "vxlan"} {
		for _, size := range []int{1, 16, 63} {
			b.Run(fmt.Sprintf("%s/%d", hook, size), func(b *testing.B) {
				f := newDirectFixture(b, hook, strings.Repeat("a", size))
				// Batch to amortize syscall cost. Report the kernel's per-run
				// time separately from Go's wall-clock time per batch.
				var total int64
				for b.Loop() {
					got, elapsed, err := f.program.Benchmark(f.packet, 1024, nil)
					if err != nil || netlink.TcAct(got) != netlink.TC_ACT_OK {
						b.Fatalf("benchmark verdict %d, error %v", got, err)
					}
					total += elapsed.Nanoseconds()
				}
				b.ReportMetric(float64(total)/float64(b.N), "ns/packet")
			})
		}
	}
}
