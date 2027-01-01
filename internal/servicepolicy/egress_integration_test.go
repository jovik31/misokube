//go:build misokube_test_bpffs

package servicepolicy

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github/misokube/pkg/ebpf/loader"
)

// The external peer has a default route back through the test node, so a
// successful exchange alone would not prove source translation. Check the
// peer address at its sockets and the replies at the original Pod sockets.
func checkPodEgressSNAT(t *testing.T, guard *Guard, policy Policy, pod LocalPod, managed, external ns.NetNS, otherPort string, uplink int) {
	t.Helper()
	const endpoint = "198.51.100.2:6443"
	address := netip.MustParseAddrPort(endpoint)
	source := Source{IP: pod.IP, IfIndex: pod.IfIndex, IfName: pod.IfName}
	if !slices.Contains(policy.Sources, source) || !slices.Contains(policy.LegacyEgress, source) {
		t.Fatalf("expected a verified native egress source: %+v", source)
	}
	publish := func(next Policy) {
		t.Helper()
		if _, err := guard.Replace(t.Context(), next, testLeaseDeadline(t)); err != nil {
			t.Fatal(err)
		}
	}
	var listener net.Listener
	var udp net.PacketConn
	var icmp *net.IPConn
	if err := external.Do(func(ns.NetNS) error {
		var err error
		listener, err = net.Listen("tcp4", endpoint)
		if err != nil {
			return err
		}
		udp, err = net.ListenPacket("udp4", endpoint)
		if err != nil {
			return err
		}
		icmp, err = net.ListenIP("ip4:icmp", &net.IPAddr{IP: address.Addr().AsSlice()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	defer udp.Close()
	defer icmp.Close()
	nodeIP := net.IP(guard.nodeIP.AsSlice())
	open := func() (net.Conn, net.Conn) {
		t.Helper()
		client, server := openProxyTCP(t, managed, endpoint, listener)
		if !server.RemoteAddr().(*net.TCPAddr).IP.Equal(nodeIP) ||
			client.LocalAddr().(*net.TCPAddr).AddrPort().Addr() != source.IP {
			t.Fatalf("unexpected TCP egress translation %s -> %s", client.LocalAddr(), server.RemoteAddr())
		}
		proxyTCPExchange(t, client, server)
		return client, server
	}
	client, server := open()
	defer client.Close()
	defer server.Close()
	datagram, err := proxyDial(managed, "udp4", endpoint)
	if err != nil {
		t.Fatal(err)
	}
	defer datagram.Close()
	peer := checkProxyUDP(t, datagram, udp, true)
	if !peer.(*net.UDPAddr).IP.Equal(nodeIP) || datagram.LocalAddr().(*net.UDPAddr).AddrPort().Addr() != source.IP {
		t.Fatalf("unexpected UDP egress translation %s -> %s", datagram.LocalAddr(), peer)
	}
	checkPodEcho(t, managed, icmp, nodeIP, true)

	// Reinstall both hooks behind the startup fence. Existing sockets
	// must retain their translated addresses after the next publication.
	publish(Policy{})
	if err := loader.EnsureServiceHooks(guard.serviceCIDR, guard.nodeIP, uplink); err != nil {
		t.Fatal(err)
	}
	publish(policy)
	proxyTCPExchange(t, client, server)
	if next := checkProxyUDP(t, datagram, udp, true); next.String() != peer.String() {
		t.Fatalf("policy refresh changed UDP source from %s to %s", peer, next)
	}

	// Remove only this source's external access. It remains a valid local
	// attachment, so a stale cached flow must not become an egress grant.
	restricted := policy
	restricted.LegacyEgress = slices.DeleteFunc(slices.Clone(policy.LegacyEgress), func(s Source) bool { return s == source })
	publish(restricted)
	expectLateUDPReplyDenied(t, datagram, udp, peer)
	checkProxyUDP(t, datagram, udp, false)
	expectProxyTCPDenied(t, managed, endpoint)
	for _, pair := range [][2]net.Conn{{server, client}, {client, server}} {
		if _, err := io.WriteString(pair[0], "late"); err != nil {
			t.Fatal(err)
		}
		pair[1].SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		var data [4]byte
		if n, err := pair[1].Read(data[:]); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("revoked TCP egress delivered %q at %s, %v", data[:n], pair[1].LocalAddr(), err)
		}
	}

	// A registered syncer's direct API exception is TCP-only and exact.
	restricted.HostAPI = []HostAPIClient{{Source: source, Destination: address}}
	publish(restricted)
	apiClient, apiServer := open()
	defer apiClient.Close()
	defer apiServer.Close()
	expectProxyTCPDenied(t, managed, otherPort)
	checkProxyUDP(t, datagram, udp, false)
	checkPodEcho(t, managed, icmp, nodeIP, false)
	publish(policy)
	checkProxyUDP(t, datagram, udp, true)
	// Reuse the same IP, interface and tenant for a different Pod. The
	// old reply must not acquire the new attachment's authorization.
	reused := policy
	reused.sourceUIDs = maps.Clone(policy.sourceUIDs)
	reused.sourceUIDs[source] = "replacement"
	checkProxyUDPReplacement(t, datagram, udp, udp, func() { publish(reused) })
	publish(policy)
	if out, err := exec.Command("iptables-save").CombinedOutput(); err != nil || bytes.Contains(out, []byte("-A ")) {
		t.Fatalf("expected no iptables rules, got %q (%v)", out, err)
	}
	t.Log("verified TCP, UDP and ICMP SNAT, hook replacement, revocation, Pod reuse and TCP-only API access")
}

func checkPodEcho(t *testing.T, managed ns.NetNS, peer *net.IPConn, nodeIP net.IP, allow bool) {
	t.Helper()
	var output []byte
	err := managed.Do(func(ns.NetNS) error {
		var err error
		output, err = exec.Command("ping", "-4", "-n", "-c", "1", "-W", "1", peer.LocalAddr().String()).CombinedOutput()
		return err
	})
	peer.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var packet [256]byte
	n, from, readErr := peer.ReadFromIP(packet[:])
	if !allow {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 || !errors.Is(readErr, os.ErrDeadlineExceeded) {
			t.Fatalf("expected denied echo, got %q (%v), peer saw %d bytes from %v (%v)", output, err, n, from, readErr)
		}
		return
	}
	if err != nil || readErr != nil || n < 8 || packet[0] != 8 || !from.IP.Equal(nodeIP) {
		t.Fatalf("expected echo from %s and a reply, got %q (%v), peer saw %d bytes from %v (%v)", nodeIP, output, err, n, from, readErr)
	}
}
