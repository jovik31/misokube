//go:build misokube_test_bpffs

package servicepolicy

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/containernetworking/plugins/pkg/ns"
	"github.com/vishvananda/netlink"
	"github/misokube/pkg/ebpf/loader"
	"github/misokube/pkg/network"
	filestore "github/misokube/pkg/store/file"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	"k8s.io/klog/v2"
	"k8s.io/utils/ptr"
)

// Run only in a private network namespace with a disposable bpffs. This test
// attaches production TC programs to real Pod veths and installs the guard.
func TestIntegrationPodProxy(t *testing.T) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("requires isolated eBPF integration container")
	}
	if links, err := net.Interfaces(); err != nil || len(links) != 1 || links[0].Name != "lo" {
		t.Fatal("requires a loopback-only network namespace")
	}
	const group = 0x4d4b
	state, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	cidr := netip.MustParsePrefix("10.96.0.0/12")
	loader.EnableNativeServices()
	if migrate, err := loader.PrepareMasqueradeMigration(); err != nil || migrate {
		t.Fatalf("fresh native bootstrap requested legacy migration: %t (%v)", migrate, err)
	}
	guard, err := NewBPFGuard(cidr, netip.MustParsePrefix("10.244.0.0/16"),
		netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("10.244.1.1"), state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guard.Replace(t.Context(), Policy{}, 0); err != nil {
		t.Fatal(err)
	}
	if migrate, err := loader.PrepareMasqueradeMigration(); err != nil || migrate {
		t.Fatalf("native restart requested legacy migration: %t (%v)", migrate, err)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("nft", "list", "tables").CombinedOutput(); err != nil || len(out) > 0 {
			t.Errorf("expected no nftables tables, got %q (%v)", out, err)
		}
	})
	f := newPolicyFixture()
	f.service.Spec.Ports = append(f.service.Spec.Ports, corev1.ServicePort{Name: "tcp", Protocol: corev1.ProtocolTCP,
		Port: 90, TargetPort: f.service.Spec.Ports[0].TargetPort})
	f.slice.Ports = append(f.slice.Ports, discoveryv1.EndpointPort{Name: ptr.To("tcp"), Protocol: ptr.To(corev1.ProtocolTCP), Port: ptr.To(int32(9090))})
	// Like a worker, give the host one routable IPv4 address and leave the
	// host-side veths unnumbered.
	node := &netlink.Dummy{LinkAttrs: netlink.LinkAttrs{Name: "worker"}}
	if err := netlink.LinkAdd(node); err != nil {
		t.Fatal(err)
	}
	if err := netlink.AddrAdd(node, &netlink.Addr{IPNet: &net.IPNet{IP: net.IPv4(192, 0, 2, 1), Mask: net.CIDRMask(24, 32)}}); err != nil {
		t.Fatal(err)
	}
	if err := netlink.LinkSetUp(node); err != nil {
		t.Fatal(err)
	}

	if err := loader.EnsureServiceHooks(cidr, guard.nodeIP); err != nil {
		t.Fatalf("%+v", err)
	}
	ops := network.NewLinux()
	ops.SetPodInterfaceGroup(group)
	var clients []ns.NetNS
	f.locals = nil
	for i, tenant := range []string{"blue", "red", "blue"} {
		pod, err := ns.TempNetNS()
		if err != nil {
			t.Fatal(err)
		}
		defer pod.Close()
		clients = append(clients, pod)
		ip := netip.MustParseAddr(f.pods[i].Status.PodIP)
		veth, err := ops.SetupVeth(fmt.Sprintf("/proc/self/fd/%d", pod.Fd()), "eth0", ip, netip.MustParseAddr("10.244.1.1"), 1450)
		if err != nil {
			t.Fatal(err)
		}
		fw, err := loader.NewServicePodPolicy(veth.HostName, tenant)
		if err != nil {
			t.Fatal(err)
		}
		defer fw.Close()
		if err := loader.WritePodTenantVeth(ip.AsSlice(), tenant, veth.HostIfIndex); err != nil {
			t.Fatal(err)
		}
		f.locals = append(f.locals, LocalPod{IP: ip, IfIndex: veth.HostIfIndex, IfName: veth.HostName, UID: f.pods[i].UID})
	}
	input := policyInputs{tenants: f.tenants, namespaces: f.namespaces, pods: f.pods, services: []*corev1.Service{f.service}, slices: []*discoveryv1.EndpointSlice{f.slice}}
	w, err := newWatcher(klog.Background(), cidr, nil, nil, func() []LocalPod { return f.locals }, guard, loader.ReplaceDNSBackends)
	if err != nil {
		t.Fatal(err)
	}
	w.proxy = true
	refresh := func() {
		t.Helper()
		if err := w.apply(t.Context(), input, testLeaseDeadline(t)); err != nil {
			t.Fatal(err)
		}
	}
	refresh()
	refresh() // exercise kernel lease renewal and pin identity check
	var tcp net.Listener
	var udp net.PacketConn
	if err := clients[2].Do(func(ns.NetNS) error {
		endpoint := f.pods[2].Status.PodIP + ":9090"
		var err error
		tcp, err = net.Listen("tcp4", endpoint)
		if err != nil {
			return err
		}
		udp, err = net.ListenPacket("udp4", endpoint)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	defer udp.Close()
	vip := f.service.Spec.ClusterIP + ":90"

	// A real TCP handshake and data in both directions require correct
	// reverse translation. A second tenant cannot reach the same listener.
	expectProxyTCPDenied(t, clients[1], vip)
	expectProxyTCPDenied(t, clients[0], f.service.Spec.ClusterIP+":91")
	for _, i := range []int{0, 2} {
		checkProxyTCP(t, clients[i], vip, tcp)
	}

	blue, err := proxyDial(clients[0], "udp4", vip)
	if err != nil {
		t.Fatal(err)
	}
	defer blue.Close()
	red, err := proxyDial(clients[1], "udp4", vip)
	if err != nil {
		t.Fatal(err)
	}
	defer red.Close()
	bluePeer := checkProxyUDP(t, blue, udp, true)
	checkProxyUDP(t, red, udp, false)

	// Both transports use port 90. Withdraw UDP while keeping TCP live,
	// then restore it on the same socket before changing the whole Service.
	ports, endpointPorts := f.service.Spec.Ports, f.slice.Ports
	f.service.Spec.Ports, f.slice.Ports = ports[1:], endpointPorts[1:]
	refresh()
	// A delayed reply still has a reverse mapping, but no longer has a grant.
	expectLateUDPReplyDenied(t, blue, udp, bluePeer)
	checkProxyUDP(t, blue, udp, false)
	checkProxyTCP(t, clients[0], vip, tcp)
	f.service.Spec.Ports, f.slice.Ports = ports, endpointPorts
	refresh()
	checkProxyUDP(t, blue, udp, true)
	t.Log("verified protocol-specific withdrawal and recovery on the same VIP and port")

	f.service.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
	f.service.Spec.SessionAffinityConfig = &corev1.SessionAffinityConfig{ClientIP: &corev1.ClientIPConfig{TimeoutSeconds: ptr.To(int32(0))}}
	refresh()
	expectProxyTCPDenied(t, clients[0], vip)
	checkProxyUDP(t, blue, udp, false)
	f.service.Spec.SessionAffinity = corev1.ServiceAffinityNone
	f.service.Spec.SessionAffinityConfig = nil
	refresh()
	checkProxyUDP(t, blue, udp, true)
	checkProxyTCP(t, clients[0], vip, tcp)
	t.Log("invalid ClientIP timeout blocks new and established flows until removed")

	checkProxyAffinityAndLocality(t, clients[0], clients[1], &input, refresh, tcp, udp)
	input.slices = nil
	refresh()
	checkProxyUDP(t, blue, udp, false)
	input.slices = []*discoveryv1.EndpointSlice{f.slice}
	refresh()
	checkProxyUDP(t, blue, udp, true)
	// Recreating the Service with the same VIP and backend must give a
	// newly authorized datagram a different return tuple on the same socket.
	checkProxyUDPReplacement(t, blue, udp, udp, func() {
		f.service.UID = "recreated"
		f.slice.OwnerReferences[0].UID = f.service.UID
		refresh()
	})
	checkProxyUDP(t, red, udp, false)
	t.Log("same UDP socket recovered across Service recreation without accepting the old generation's reply")
	fresh, err := proxyDial(clients[0], "udp4", vip)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	checkProxyUDP(t, fresh, udp, true)
	checkHostListeners(t, guard, f.locals, clients[0], clients[2], w.last)
}

func proxyDial(client ns.NetNS, proto, address string) (net.Conn, error) {
	var conn net.Conn
	err := client.Do(func(ns.NetNS) error {
		var err error
		conn, err = net.DialTimeout(proto, address, 500*time.Millisecond)
		return err
	})
	return conn, err
}

func expectProxyTCPDenied(t *testing.T, client ns.NetNS, address string) {
	t.Helper()
	conn, err := proxyDial(client, "tcp4", address)
	if conn != nil {
		conn.Close()
	}
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("expected TCP timeout to %s, got %v", address, err)
	}
}

func checkProxyTCP(t *testing.T, clientNS ns.NetNS, address string, listener net.Listener) {
	t.Helper()
	client, server := openProxyTCP(t, clientNS, address, listener)
	defer client.Close()
	defer server.Close()
	proxyTCPExchange(t, client, server)
	t.Logf("TCP client %s reached %s via %s", client.LocalAddr(), server.LocalAddr(), client.RemoteAddr())
}

func openProxyTCP(t *testing.T, clientNS ns.NetNS, address string, listener net.Listener) (net.Conn, net.Conn) {
	t.Helper()
	client, err := proxyDial(clientNS, "tcp4", address)
	if err != nil {
		t.Fatalf("TCP to %s: %v", address, err)
	}
	if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(time.Second)); err != nil {
		client.Close()
		t.Fatal(err)
	}
	server, err := listener.Accept()
	if err != nil {
		client.Close()
		t.Fatalf("waiting for %s to reach %s: %v", address, listener.Addr(), err)
	}
	return client, server
}

func checkProxyUDP(t *testing.T, c net.Conn, udp net.PacketConn, allow bool) net.Addr {
	t.Helper()
	peer := proxyUDPRequest(t, c, udp, allow)
	if allow {
		proxyUDPReply(t, c, udp, peer)
	}
	return peer
}

func proxyUDPRequest(t *testing.T, c net.Conn, udp net.PacketConn, allow bool) net.Addr {
	t.Helper()
	if _, err := io.WriteString(c, "udp"); err != nil {
		t.Fatal(err)
	}
	udp.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var data [8]byte
	n, peer, err := udp.ReadFrom(data[:])
	if !allow {
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("unexpected UDP delivery: %q, %v", data[:n], err)
		}
		return nil
	}
	if err != nil || string(data[:n]) != "udp" {
		t.Fatalf("UDP request to %s from %s: %q, %v", udp.LocalAddr(), c.LocalAddr(), data[:n], err)
	}
	return peer
}

func proxyUDPReply(t *testing.T, c net.Conn, udp net.PacketConn, peer net.Addr) {
	t.Helper()
	if _, err := udp.WriteTo([]byte("reply"), peer); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(time.Second))
	var data [8]byte
	n, err := c.Read(data[:])
	if err != nil || string(data[:n]) != "reply" {
		t.Fatalf("UDP reply: %q, %v", data[:n], err)
	}
}

func expectLateUDPReplyDenied(t *testing.T, c net.Conn, udp net.PacketConn, peer net.Addr) {
	t.Helper()
	if _, err := udp.WriteTo([]byte("late"), peer); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var data [8]byte
	if n, err := c.Read(data[:]); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("stale UDP reply from %s to %s delivered %q, %v", udp.LocalAddr(), peer, data[:n], err)
	}
}

func checkProxyUDPReplacement(t *testing.T, c net.Conn, old, next net.PacketConn, replace func()) {
	t.Helper()
	// Hold one reply until a new request on the same connected client
	// socket has reached the replacement. Both servers are still live.
	held := proxyUDPRequest(t, c, old, true)
	replace()
	current := proxyUDPRequest(t, c, next, true)
	if old.LocalAddr().String() == next.LocalAddr().String() && held.String() == current.String() {
		t.Fatalf("replacement reused the old UDP return tuple %s → %s", old.LocalAddr(), held)
	}
	expectLateUDPReplyDenied(t, c, old, held)
	proxyUDPReply(t, c, next, current)
}

func checkProxyAffinityAndLocality(t *testing.T, client, foreign ns.NetNS, input *policyInputs, refresh func(), local net.Listener, localUDP net.PacketConn) {
	t.Helper()
	// Model an off-node route with a separate, reachable peer outside the
	// managed veth group. Only the original backend has a local CNI binding.
	peer, err := ns.TempNetNS()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	ip := netip.MustParseAddr("10.244.3.8")
	veth, err := network.NewLinux().SetupVeth(fmt.Sprintf("/proc/self/fd/%d", peer.Fd()), "eth0",
		ip, netip.MustParseAddr("10.244.3.1"), 1450)
	if err != nil {
		t.Fatal(err)
	}
	tunnel, err := loader.NewServiceNodeRouter(veth.HostName)
	if err != nil {
		t.Fatalf("%+v", err)
	}
	defer tunnel.Close()
	var remote net.Listener
	var remoteUDP net.PacketConn
	if err := peer.Do(func(ns.NetNS) error {
		var err error
		remote, err = net.Listen("tcp4", ip.String()+":9090")
		if err == nil {
			remoteUDP, err = net.ListenPacket("udp4", ip.String()+":9090")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	defer remoteUDP.Close()
	svc := input.services[0]
	vip := svc.Spec.ClusterIP + ":90"
	// Keep UDP sockets open so each new connection uses a different source
	// port. Each TCP exchange likewise opens a fresh connection.
	var sockets []net.Conn
	defer func() {
		for _, conn := range sockets {
			conn.Close()
		}
	}()
	probe := func(tcp net.Listener, udp net.PacketConn) {
		t.Helper()
		checkProxyTCP(t, client, vip, tcp)
		conn, err := proxyDial(client, "udp4", vip)
		if err != nil {
			t.Fatal(err)
		}
		sockets = append(sockets, conn)
		checkProxyUDP(t, conn, udp, true)
	}
	pods, slices := input.pods, input.slices
	pod := pods[2].DeepCopy()
	pod.Name, pod.UID, pod.Spec.NodeName, pod.Status.PodIP = "other", "other", "remote", ip.String()
	slice := slices[0].DeepCopy()
	slice.Name = "remote"
	ep := &slice.Endpoints[0]
	ep.Addresses[0], ep.TargetRef.Name, ep.TargetRef.UID = pod.Status.PodIP, pod.Name, pod.UID
	svc.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
	input.pods, input.slices = append(pods, pod), []*discoveryv1.EndpointSlice{slice}
	refresh()
	// A reachable endpoint without a remote identity must not be sent
	// traffic as a host listener, even if its EndpointSlice is ready.
	unbound, err := proxyDial(client, "udp4", vip)
	if err != nil {
		t.Fatal(err)
	}
	defer unbound.Close()
	checkProxyUDP(t, unbound, remoteUDP, false)
	if err := loader.WritePodTenantVeth(ip.AsSlice(), "blue", -1); err != nil {
		t.Fatal(err)
	}
	checkProxyUDP(t, unbound, remoteUDP, true)
	probe(remote, remoteUDP)
	// The new local backend sorts first. The remote affinity binding
	// must follow its endpoint from slot one to slot two on both transports.
	input.slices = append(input.slices, slices[0])
	refresh()
	for range 6 {
		probe(remote, remoteUDP)
	}
	expectProxyTCPDenied(t, foreign, vip)
	t.Log("verified ClientIP across TCP and UDP source-port changes and backend reordering")
	svc.Spec.InternalTrafficPolicy = ptr.To(corev1.ServiceInternalTrafficPolicyLocal)
	refresh()
	probe(local, localUDP)
	input.slices = input.slices[:1]
	refresh()
	expectProxyTCPDenied(t, client, vip)
	input.pods, input.slices = pods, slices
	refresh()
	probe(local, localUDP)
	svc.Spec.InternalTrafficPolicy = nil
	svc.Spec.SessionAffinity = corev1.ServiceAffinityNone
	t.Log("verified Local policy rejects a reachable nonlocal backend and accepts a local binding")

	// Redirect an existing client from the remote backend to the local one
	// by changing only the ready EndpointSlice. Keep the old Pod reachable.
	input.pods, input.slices = append(pods, pod), []*discoveryv1.EndpointSlice{slice}
	refresh()
	checkProxyUDPReplacement(t, unbound, remoteUDP, localUDP, func() {
		input.slices = slices
		refresh()
	})
	t.Log("same UDP socket reached the replacement backend and rejected the retired backend's delayed reply")
	input.pods = pods
	refresh()
}

func proxyTCPExchange(t *testing.T, client, server net.Conn) {
	t.Helper()
	for _, pair := range [][2]net.Conn{{client, server}, {server, client}} {
		if _, err := io.WriteString(pair[0], "ok"); err != nil {
			t.Fatal(err)
		}
		pair[1].SetReadDeadline(time.Now().Add(time.Second))
		var data [2]byte
		if _, err := io.ReadFull(pair[1], data[:]); err != nil || string(data[:]) != "ok" {
			t.Fatalf("TCP exchange: %q, %v", data, err)
		}
	}
}

func checkHostListeners(t *testing.T, guard *Guard, locals []LocalPod, managed, backend ns.NetNS, policy Policy) {
	// Use a separate, unmanaged interface to model an external API client.
	external, err := ns.TempNetNS()
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	underlayVeth, err := network.NewLinux().SetupVeth(fmt.Sprintf("/proc/self/fd/%d", external.Fd()), "eth0",
		netip.MustParseAddr("198.51.100.2"), netip.MustParseAddr("198.51.100.1"), 1450)
	if err != nil {
		t.Fatal(err)
	}
	if err := loader.EnsureServiceHooks(guard.serviceCIDR, guard.nodeIP, underlayVeth.HostIfIndex); err != nil {
		t.Fatal(err)
	}
	// Before registration, the simulated second worker is reachable through
	// native egress. Registering the NodePort must block that path before SNAT.
	const secondWorker = "198.51.100.2:31443"
	var underlay net.Listener
	if err := external.Do(func(ns.NetNS) error {
		var err error
		underlay, err = net.Listen("tcp4", secondWorker)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	defer underlay.Close()
	checkPodEgressSNAT(t, guard, policy, locals[0], managed, external, secondWorker, underlayVeth.HostIfIndex)
	checkProxyTCP(t, managed, secondWorker, underlay)
	var listener net.Listener
	if err := backend.Do(func(ns.NetNS) error {
		var err error
		listener, err = net.Listen("tcp4", "10.244.2.7:8443")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	api, err := net.Listen("tcp4", "192.0.2.1:6443")
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	np := nodePortFixture()
	np.nodeIP = netip.MustParseAddr("192.0.2.1")
	policy.nodeIPs = []netip.Addr{np.nodeIP, netip.MustParseAddr("198.51.100.2")}
	policy.host = compileHostProxy(guard.serviceCIDR, np)
	bindLocalHostBackends(policy.host, locals)
	host := hostProxyFixture()
	host.slices[2].Endpoints[0].Addresses[0] = np.nodeIP.String()
	for key, rows := range compileHostProxy(guard.serviceCIDR, host) {
		policy.host[key] = rows
	}
	if _, err := guard.Replace(t.Context(), policy, testLeaseDeadline(t)); err != nil {
		t.Fatal(err)
	}
	expectProxyTCPDenied(t, managed, "192.0.2.1:31443")
	expectProxyTCPDenied(t, managed, secondWorker)
	t.Log("managed Pod denied the local and second worker's vCluster HTTPS NodePorts")
	fromHost, err := net.DialTimeout("tcp4", "10.96.0.1:443", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer fromHost.Close()
	toAPI, err := api.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer toAPI.Close()
	proxyTCPExchange(t, fromHost, toAPI)
	var client net.Conn
	if err := external.Do(func(ns.NetNS) error {
		var err error
		client, err = net.DialTimeout("tcp4", "192.0.2.1:31443", time.Second)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	proxyTCPExchange(t, client, server)
	if server.RemoteAddr().(*net.TCPAddr).IP.String() != np.nodeIP.String() {
		t.Fatalf("NodePort source %s", server.RemoteAddr())
	}
	t.Log("verified host API ClusterIP and external vCluster HTTPS NodePort")
	policy.host = nil
	if _, err := guard.Replace(t.Context(), policy, testLeaseDeadline(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(client, "late"); err != nil {
		t.Fatal(err)
	}
	server.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var data [4]byte
	if n, err := server.Read(data[:]); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("withdrawn NodePort delivered %q, %v", data[:n], err)
	}
	// Reuse the exact frontend and backend tuples with a new allocation.
	// A fresh flow should work while an old reply fails its mark check.
	np.addresses[0].UID = "replacement"
	policy.host = compileHostProxy(guard.serviceCIDR, np)
	bindLocalHostBackends(policy.host, locals)
	if _, err := guard.Replace(t.Context(), policy, testLeaseDeadline(t)); err != nil {
		t.Fatal(err)
	}
	checkProxyTCP(t, external, "192.0.2.1:31443", listener)
	if _, err := io.WriteString(server, "late"); err != nil {
		t.Fatal(err)
	}
	client.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, err := client.Read(data[:]); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("reallocated NodePort accepted a stale reply %q, %v", data[:n], err)
	}
}
