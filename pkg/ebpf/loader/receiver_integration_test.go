//go:build misokube_test_bpffs

package loader

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
)

// Loopback supplies inner IPv4 packets without a Pod filter or a real tunnel.
// Both protocols use the same ingress program and private identity maps.
func TestIntegrationReceiverDelivery(t *testing.T) {
	f := loadDirectProgram(t, "vxlan", "tenant-a")
	src, dst := net.IPv4(127, 0, 0, 2), net.IPv4(127, 0, 0, 3)
	local := f.dest
	local.VethIfindex = attachReceiver(t, f)
	putDirectValue(t, f.pods, ipToU32(dst), local)
	putDirectValue(t, f.identities, ipToU32(dst), f.identity)

	t.Run("udp4", func(t *testing.T) {
		checkReceiver(t, f, ipToU32(src), udpProbe(t, src, dst))
	})
	t.Run("tcp4", func(t *testing.T) {
		checkReceiver(t, f, ipToU32(src), tcpProbe(t, src, dst))
	})
}

func attachReceiver(t *testing.T, f *directProgram) uint32 {
	t.Helper()
	links, err := netlink.LinkList()
	if err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 || links[0].Attrs().Name != "lo" {
		t.Fatal("requires a loopback-only network namespace")
	}
	index := links[0].Attrs().Index
	qdisc := &netlink.GenericQdisc{
		QdiscAttrs: netlink.QdiscAttrs{
			LinkIndex: index, Handle: netlink.MakeHandle(0xffff, 0), Parent: netlink.HANDLE_CLSACT,
		},
		QdiscType: "clsact",
	}
	// Require exclusive ownership. Never replace a pre-existing filter.
	if err := netlink.QdiscAdd(qdisc); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := netlink.QdiscDel(qdisc); err != nil {
			t.Error(err)
		}
	})
	filter := newTCBpfFilter(index, netlink.HANDLE_MIN_INGRESS, f.program.FD(), "misokube_node_ingress")
	if err := netlink.FilterAdd(filter); err != nil {
		t.Fatal(err)
	}
	info, err := f.program.Info()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("receiver program tag=%s", info.Tag)
	return uint32(index)
}

// A timeout alone cannot pass a negative control. Verify the drop counters
// and repeat delivery on the same listener after each denial.
func checkReceiver(t *testing.T, f *directProgram, src uint32, probe func(string, bool)) {
	t.Helper()
	stats := func() PktStats {
		t.Helper()
		s, err := getPercpuStats(f.stats, 0)
		if err != nil {
			t.Fatal(err)
		}
		return *s
	}
	foreign := f.identity
	foreign.Tenant, _ = tcFirewallTenantConstants("tenant-b")
	expired := f.identity
	expired.Expires = 0
	for _, step := range []struct {
		name  string
		id    directIdentity
		allow bool
	}{
		{"before", f.identity, true},
		{"foreign", foreign, false},
		{"restored", f.identity, true},
		{"expired", expired, false},
		{"renewed", f.identity, true},
	} {
		// Keep both maps consistent even for a foreign source.
		remote := f.source
		remote.Tenant = step.id.Tenant
		putDirectValue(t, f.pods, src, remote)
		putDirectValue(t, f.identities, src, step.id)
		before := stats()
		probe(step.name, step.allow)
		after := stats()
		rx, drops := after.RxPackets-before.RxPackets, after.Dropped-before.Dropped
		t.Logf("%s allowed=%t ingress=%d dropped=%d", step.name, step.allow, rx, drops)
		if rx == 0 || (step.allow && drops != 0) || (!step.allow && drops != rx) {
			t.Fatalf("%s: unexpected receiver counters", step.name)
		}
	}
}

const denyWindow = 250 * time.Millisecond

func udpProbe(t *testing.T, src, dst net.IP) func(string, bool) {
	t.Helper()
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: dst})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	client, err := net.DialUDP("udp4", &net.UDPAddr{IP: src}, server.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return func(payload string, allow bool) {
		t.Helper()
		if _, err := client.Write([]byte(payload)); err != nil {
			t.Fatal(err)
		}
		wait := time.Second
		if !allow {
			wait = denyWindow
		}
		if err := server.SetReadDeadline(time.Now().Add(wait)); err != nil {
			t.Fatal(err)
		}
		var buf [64]byte
		n, err := server.Read(buf[:])
		if !allow {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("%s: expected no UDP delivery, received %q, err=%v", payload, buf[:n], err)
			}
			return
		}
		if err != nil || string(buf[:n]) != payload {
			t.Fatalf("%s: UDP received %q, err=%v", payload, buf[:n], err)
		}
	}
}

func tcpProbe(t *testing.T, src, dst net.IP) func(string, bool) {
	t.Helper()
	server, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: dst})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	return func(payload string, allow bool) {
		t.Helper()
		dialer := net.Dialer{LocalAddr: &net.TCPAddr{IP: src}, Timeout: time.Second}
		if !allow {
			dialer.Timeout = denyWindow
		}
		client, err := dialer.Dial("tcp4", server.Addr().String())
		if client != nil {
			defer client.Close()
		}
		if !allow {
			var timeout net.Error
			if !errors.As(err, &timeout) || !timeout.Timeout() {
				t.Fatalf("%s: expected TCP handshake timeout, got %v", payload, err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(dialer.Timeout)
		if err := server.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		conn, err := server.Accept()
		if conn != nil {
			defer conn.Close()
		}
		if !allow {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("%s: expected no TCP connection at the server, got %v", payload, err)
			}
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if err := client.SetWriteDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(client, payload); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != payload {
			t.Fatalf("%s: TCP received %q, err=%v", payload, buf, err)
		}
	}
}
