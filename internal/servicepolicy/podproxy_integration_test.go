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
	guard, err := NewGuard(cidr, group, "misokube-vxlan0", state)
	if err != nil {
		t.Fatal(err)
	}
	guard.EnableServiceProxy()
	if _, err := guard.Replace(t.Context(), Policy{}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if t.Failed() {
			dump, _ := exec.Command("nft", "list", "table", "ip", guardTable).CombinedOutput()
			t.Logf("%s", dump)
		}
	}()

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
		if err := w.apply(t.Context(), input); err != nil {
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
	checkUDP := func(c net.Conn, allow bool) net.Addr {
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
			t.Fatalf("UDP request: %q, %v", data[:n], err)
		}
		if _, err := udp.WriteTo([]byte("reply"), peer); err != nil {
			t.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(time.Second))
		n, err = c.Read(data[:])
		if err != nil || string(data[:n]) != "reply" {
			t.Fatalf("UDP reply: %q, %v", data[:n], err)
		}
		return peer
	}
	bluePeer := checkUDP(blue, true)
	checkUDP(red, false)

	// Both transports use port 90. Withdraw UDP while keeping TCP live,
	// then restore it on the same socket before changing the whole Service.
	ports, endpointPorts := f.service.Spec.Ports, f.slice.Ports
	f.service.Spec.Ports, f.slice.Ports = ports[1:], endpointPorts[1:]
	refresh()
	// A delayed reply still matches conntrack, but no longer has a grant.
	if _, err := udp.WriteTo([]byte("late"), bluePeer); err != nil {
		t.Fatal(err)
	}
	blue.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	var late [8]byte
	if n, err := blue.Read(late[:]); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("withdrawn UDP reply delivered %q, %v", late[:n], err)
	}
	checkUDP(blue, false)
	checkProxyTCP(t, clients[0], vip, tcp)
	f.service.Spec.Ports, f.slice.Ports = ports, endpointPorts
	refresh()
	checkUDP(blue, true)
	t.Log("verified protocol-specific withdrawal and recovery on the same VIP and port")

	f.service.Spec.SessionAffinity = corev1.ServiceAffinityClientIP
	refresh()
	expectProxyTCPDenied(t, clients[0], vip)
	checkUDP(blue, false)
	f.service.Spec.SessionAffinity = corev1.ServiceAffinityNone
	refresh()
	checkUDP(blue, true)
	checkProxyTCP(t, clients[0], vip, tcp)
	t.Log("unsupported ClientIP affinity blocks new and established flows until removed")

	checkProxyLocality(t, clients[0], &input, refresh, tcp)
	input.slices = nil
	refresh()
	checkUDP(blue, false)
	input.slices = []*discoveryv1.EndpointSlice{f.slice}
	refresh()
	checkUDP(blue, true)
	// Even an identical new Service cannot inherit the old connection.
	f.service.UID = "recreated"
	f.slice.OwnerReferences[0].UID = f.service.UID
	refresh()
	checkUDP(blue, false)
	fresh, err := proxyDial(clients[0], "udp4", vip)
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	checkUDP(fresh, true)
	checkHostListeners(t, guard, node, clients[0], clients[2], w.last)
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
	client, err := proxyDial(clientNS, "tcp4", address)
	if err != nil {
		t.Fatalf("TCP to %s: %v", address, err)
	}
	defer client.Close()
	if err := listener.(*net.TCPListener).SetDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	server, err := listener.Accept()
	if err != nil {
		t.Fatalf("waiting for %s to reach %s: %v", address, listener.Addr(), err)
	}
	defer server.Close()
	proxyTCPExchange(t, client, server)
	t.Logf("TCP client %s reached %s via %s", client.LocalAddr(), server.LocalAddr(), client.RemoteAddr())
}

func checkProxyLocality(t *testing.T, client ns.NetNS, input *policyInputs, refresh func(), local net.Listener) {
	t.Helper()
	// Model an off-node route with a separate, reachable peer outside the
	// managed veth group. Only the original backend has a local CNI binding.
	peer, err := ns.TempNetNS()
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	ip := netip.MustParseAddr("10.244.3.8")
	if _, err := network.NewLinux().SetupVeth(fmt.Sprintf("/proc/self/fd/%d", peer.Fd()), "eth0",
		ip, netip.MustParseAddr("10.244.3.1"), 1450); err != nil {
		t.Fatal(err)
	}
	var remote net.Listener
	if err := peer.Do(func(ns.NetNS) error {
		var err error
		remote, err = net.Listen("tcp4", ip.String()+":9090")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	defer remote.Close()
	svc := input.services[0]
	vip := svc.Spec.ClusterIP + ":90"
	pods, slices := input.pods, input.slices
	pod := pods[2].DeepCopy()
	pod.Name, pod.UID, pod.Spec.NodeName, pod.Status.PodIP = "other", "other", "remote", ip.String()
	slice := slices[0].DeepCopy()
	ep := &slice.Endpoints[0]
	ep.Addresses[0], ep.TargetRef.Name, ep.TargetRef.UID = pod.Status.PodIP, pod.Name, pod.UID
	input.pods, input.slices = append(pods, pod), []*discoveryv1.EndpointSlice{slice}
	refresh()
	checkProxyTCP(t, client, vip, remote)
	svc.Spec.InternalTrafficPolicy = ptr.To(corev1.ServiceInternalTrafficPolicyLocal)
	refresh()
	expectProxyTCPDenied(t, client, vip)
	input.pods, input.slices = pods, slices
	refresh()
	checkProxyTCP(t, client, vip, local)
	svc.Spec.InternalTrafficPolicy = nil
	refresh()
	t.Log("verified Local policy rejects a reachable nonlocal backend and accepts a local binding")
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

func checkHostListeners(t *testing.T, guard *Guard, node netlink.Link, managed, backend ns.NetNS, policy Policy) {
	// Use a separate, unmanaged interface to model an external API client.
	external, err := ns.TempNetNS()
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	if _, err := network.NewLinux().SetupVeth(fmt.Sprintf("/proc/self/fd/%d", external.Fd()), "eth0",
		netip.MustParseAddr("198.51.100.2"), netip.MustParseAddr("198.51.100.1"), 1450); err != nil {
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
	// Host OUTPUT needs an initial route before netfilter translates the VIP.
	_, dst, _ := net.ParseCIDR(guard.serviceCIDR.String())
	if err := netlink.RouteAdd(&netlink.Route{LinkIndex: node.Attrs().Index, Dst: dst, Scope: netlink.SCOPE_LINK}); err != nil {
		t.Fatal(err)
	}
	api, err := net.Listen("tcp4", "192.0.2.1:6443")
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	np := nodePortFixture()
	np.nodeIP = netip.MustParseAddr("192.0.2.1")
	policy.nodeIPs = []netip.Addr{np.nodeIP, netip.MustParseAddr("198.51.100.2")}
	policy.host = compileHostProxy(guard.serviceCIDR, np)
	host := hostProxyFixture()
	host.slices[2].Endpoints[0].Addresses[0] = np.nodeIP.String()
	for key, rows := range compileHostProxy(guard.serviceCIDR, host) {
		policy.host[key] = rows
	}
	if _, err := guard.Replace(t.Context(), policy); err != nil {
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
	if _, err := guard.Replace(t.Context(), policy); err != nil {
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
}
