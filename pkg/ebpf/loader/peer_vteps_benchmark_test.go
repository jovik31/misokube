//go:build misokube_test_bpffs

package loader

import (
	"fmt"
	"net/netip"
	"os"
	"testing"
)

// Run in the disposable integration container. These benchmarks operate on
// private, unpinned kernel maps. No links, routes or host pins are required.
func BenchmarkPeerVTEPs(b *testing.B) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		b.Skip("requires isolated eBPF integration container")
	}
	for _, size := range []int{3, 32, 128, 512} {
		for _, mode := range []string{"steady", "change", "verify"} {
			b.Run(fmt.Sprintf("%s/%d", mode, size), func(b *testing.B) {
				table, err := newPeerVTEPsMap()
				if err != nil {
					b.Fatal(err)
				}
				defer table.Close()
				router := NodeRouter{peerVTEPs: table}
				peers := make(map[netip.Addr][6]byte, size)
				var target netip.Addr
				for i := range size {
					target = netip.AddrFrom4([4]byte{10, byte(i >> 8), byte(i), 1})
					peers[target] = [6]byte{2, 0, 0, byte(i >> 8), byte(i), 1}
				}
				if err := router.ReplacePeerVTEPs(peers); err != nil {
					b.Fatal(err)
				}
				if err := router.CheckPeerVTEPs(peers); err != nil {
					b.Fatal(err)
				}
				b.ReportAllocs()
				for b.Loop() {
					if mode == "change" {
						mac := peers[target]
						mac[5] ^= 1
						peers[target] = mac
					}
					if mode == "verify" {
						err = router.CheckPeerVTEPs(peers)
					} else {
						err = router.ReplacePeerVTEPs(peers)
					}
					if err != nil {
						b.Fatal(err)
					}
				}
				if err := router.CheckPeerVTEPs(peers); err != nil {
					b.Fatal(err)
				}
			})
		}
	}
}
