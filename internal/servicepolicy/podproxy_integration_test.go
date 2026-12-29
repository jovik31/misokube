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
	dial := func(i int, proto string) (net.Conn, error) {
		var conn net.Conn
		err := clients[i].Do(func(ns.NetNS) error {
			var err error
			conn, err = net.DialTimeout(proto, vip, 500*time.Millisecond)
			return err
		})
		return conn, err
	}

	// A real TCP handshake and data in both directions require correct
	// reverse translation. A second tenant cannot reach the same listener.
	denied, err := dial(1, "tcp4")
	if denied != nil {
		denied.Close()
	}
	var timeout net.Error
	if !errors.As(err, &timeout) || !timeout.Timeout() {
		t.Fatalf("foreign TCP: %v", err)
	}
	for _, i := range []int{0, 2} {
		client, err := dial(i, "tcp4")
		if err != nil {
			t.Fatalf("client %d TCP: %v", i, err)
		}
		defer client.Close()
		server, err := tcp.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer server.Close()
		proxyTCPExchange(t, client, server)
		t.Logf("TCP client %d reached %s via %s", i, server.LocalAddr(), client.RemoteAddr())
	}

	blue, err := dial(0, "udp4")
	if err != nil {
		t.Fatal(err)
	}
	defer blue.Close()
	red, err := dial(1, "udp4")
	if err != nil {
		t.Fatal(err)
	}
	defer red.Close()
	checkUDP := func(c net.Conn, allow bool) {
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
			return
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
	}
	checkUDP(blue, true)
	checkUDP(red, false)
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
	fresh, err := dial(0, "udp4")
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	checkUDP(fresh, true)
	checkHostListeners(t, guard, node, clients[2], w.last)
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

func checkHostListeners(t *testing.T, guard *Guard, node netlink.Link, backend ns.NetNS, policy Policy) {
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
	policy.nodeIPs = []netip.Addr{np.nodeIP}
	policy.host = compileHostProxy(guard.serviceCIDR, np)
	host := hostProxyFixture()
	host.slices[2].Endpoints[0].Addresses[0] = np.nodeIP.String()
	for key, rows := range compileHostProxy(guard.serviceCIDR, host) {
		policy.host[key] = rows
	}
	if _, err := guard.Replace(t.Context(), policy); err != nil {
		t.Fatal(err)
	}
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
