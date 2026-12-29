//go:build misokube_test_bpffs

package loader

import (
	"errors"
	"testing"
	"time"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

func checkServiceExpiry(t *testing.T, coll *ebpf.Collection) {
	for i, tc := range []struct {
		state string
		idle  time.Duration
	}{
		{"opening", time.Minute},
		{"active", 2 * time.Hour},
		{"client-fin", 5 * time.Minute},
		{"server-fin", 5 * time.Minute},
		{"closing", 30 * time.Second},
		{"reset", 5 * time.Second},
		{"udp", 2 * time.Minute},
	} {
		t.Run(tc.state, func(t *testing.T) {
			proto := uint8(unix.IPPROTO_TCP)
			if tc.state == "udp" {
				proto = unix.IPPROTO_UDP
			}
			f := newNativeFlow(t, coll, uint16(41000+i), proto)
			switch tc.state {
			case "udp":
				f.request(0)
			case "opening":
				f.request(tcpSYN)
			default:
				wire := f.handshake()
				if tc.state == "client-fin" || tc.state == "closing" {
					f.expect(f.key, wire, tcpFIN|tcpACK)
				}
				if tc.state == "server-fin" || tc.state == "closing" {
					f.expect(reverseTuple(wire), reverseTuple(f.key), tcpFIN|tcpACK)
				}
				if tc.state == "reset" {
					f.expect(f.key, wire, tcpRST|tcpACK)
				}
			}

			forward := coll.Maps["tc_svc_fwd"]
			var flow statusFlow
			if err := forward.Lookup(f.key, &flow); err != nil {
				t.Fatal(err)
			}
			if proto == unix.IPPROTO_TCP && flow.tcpState() != tc.state {
				t.Fatalf("unexpected TCP state %q", flow.tcpState())
			}
			// Age only the kernel timestamp. On a freshly booted worker
			// the oldest live timestamp is 1 and zero forces retirement.
			seen := time.Duration(flow.Seen)
			for _, age := range []time.Duration{tc.idle - time.Second, tc.idle} {
				flow.Seen = uint64(max(seen-age, 1))
				expired := age == tc.idle
				if expired && seen <= age {
					t.Logf("uptime below %v, checking forced retirement", tc.idle)
					flow.Seen = 0
				}
				if err := forward.Put(f.key, flow); err != nil {
					t.Fatal(err)
				}
				if expired {
					f.drop(reverseTuple(flow.Wire), tcpACK)
				}
				if err := runServiceCollector(coll.Programs["tc_svc_gc"]); err != nil {
					t.Fatal(err)
				}
				var got statusFlow
				err := forward.Lookup(f.key, &got)
				if expired && !errors.Is(err, ebpf.ErrKeyNotExist) {
					t.Fatalf("flow survived %v idle: %v", age, err)
				}
				if !expired && (err != nil || got != flow) {
					t.Fatalf("collector changed a live flow at %v idle: %+v (%v)", age, got, err)
				}
			}
		})
	}
}
