package loader

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
)

func TestIntegrationVXLANRedirectPinLoss(t *testing.T) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("set MISOKUBE_EBPF_INTEGRATION=1 to run privileged eBPF integration tests")
	}
	if err := ensureBPFFSMounted(BPFFSRoot); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(BPFFSRoot, "vxlan_pin_")
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(dir)
	pin := tcMapPin{path: dir + "/redirect", spec: tcVXLANIfIndexMapSpec()}
	// Keep the old reference open, like an already attached Pod TC program.
	original, err := pin.open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer original.Close()
	defer os.Remove(pin.path)
	if err := original.Put(uint32(0), uint32(17)); err != nil {
		t.Fatal(err)
	}
	reopened, err := pin.open(false)
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
	if err := original.Unpin(); err != nil {
		t.Fatal(err)
	}
	assertFenced := func() {
		t.Helper()
		for _, bootstrap := range []bool{false, true} {
			if m, err := pin.open(bootstrap); err == nil {
				m.Close()
				t.Fatalf("adopted a different redirect map (bootstrap %t)", bootstrap)
			}
		}
	}
	assertFenced()
	if _, err := os.Stat(pin.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("repair recreated an unlinked pin: %v", err)
	}
	// Simulate a fresh agent that reloads every Pod onto the new map.
	restart := tcMapPin{path: pin.path, spec: pin.spec}
	next, err := restart.open(true)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	if err := next.Put(uint32(0), uint32(18)); err != nil {
		t.Fatal(err)
	}
	assertFenced()
	var got uint32
	if err := original.Lookup(uint32(0), &got); err != nil || got != 17 {
		t.Fatalf("old map no longer retained: %d, %v", got, err)
	}
}

// A same-name filter at precisely the old hook is still a different program.
// Retiring stale userspace handles must not tear down the new attachment.
func TestIntegrationNodeRouterAttachment(t *testing.T) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("set MISOKUBE_EBPF_INTEGRATION=1 to run privileged eBPF integration tests")
	}
	const name = "miso-tc-check"
	link := addIntegrationDummy(t, name)
	index := link.Attrs().Index
	old, err := NewNodeRouter(name)
	if err != nil {
		t.Fatal(err)
	}
	defer old.Release()
	if err := old.CheckAttachment(index); err != nil {
		t.Fatal(err)
	}
	if err := old.CheckAttachment(index + 1); err == nil {
		t.Fatal("accepted a different interface index")
	}
	next, err := NewNodeRouter(name)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Release()
	if err := old.CheckAttachment(index); err == nil {
		t.Fatal("accepted a different program in the same slot")
	}
	if err := old.Release(); err != nil {
		t.Fatal(err)
	}
	if err := next.CheckAttachment(index); err != nil {
		t.Fatal(err)
	}
	if err := netlink.FilterDel(next.ingressFilter); err != nil {
		t.Fatal(err)
	}
	if err := next.CheckAttachment(index); err == nil {
		t.Fatal("accepted missing TC filter")
	}
	peers, err := newPeerVTEPsMap()
	if err != nil {
		t.Fatal(err)
	}
	defer peers.Close()
	router := NodeRouter{peerVTEPs: peers}
	ip := netip.MustParseAddr("10.244.2.1")
	want := map[netip.Addr][6]byte{ip: {2, 0, 0, 0, 0, 1}}
	if err := router.ReplacePeerVTEPs(want); err != nil {
		t.Fatal(err)
	}
	if err := router.CheckPeerVTEPs(want); err != nil {
		t.Fatal(err)
	}
	if err := router.CheckPeerVTEPs(nil); err == nil {
		t.Fatal("accepted unexpected peer")
	}
	if err := peers.Delete(ip.As4()); err != nil {
		t.Fatal(err)
	}
	if err := router.CheckPeerVTEPs(want); err == nil {
		t.Fatal("accepted missing peer")
	}
}

// Exercise the plain VXLAN receiver with decapsulated packets and private
// maps. Program.Test returns the TC decision without transmitting a packet.
func TestIntegrationNodeRouterRemoteSources(t *testing.T) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("set MISOKUBE_EBPF_INTEGRATION=1 to run privileged eBPF integration tests")
	}

	var router nodeRouterObjects
	if err := loadPreparedNodeRouterObjects(&router, nil, false); err != nil {
		t.Fatal(err)
	}
	defer router.Close()

	const remote = ^uint32(0)
	endpoint := func(host byte, tenant string, ifindex uint32) net.IP {
		t.Helper()
		ip := net.IPv4(10, 244, 0, host).To4()
		value := tcPodIDValue{VethIfindex: ifindex}
		copy(value.Tenant[:], tenant)
		if err := router.TcPodIDs.Put(ipToU32(ip), value); err != nil {
			t.Fatal(err)
		}
		return ip
	}
	localA := endpoint(1, "tenant-a", 10)
	localDefault := endpoint(2, defaultTenantName, 11)
	remoteA := endpoint(3, "tenant-a", remote)
	remoteB := endpoint(4, "tenant-b", remote)
	remoteDefault := endpoint(5, defaultTenantName, remote)
	unknown := net.IPv4(10, 244, 0, 6).To4()

	for _, tt := range []struct {
		name     string
		src, dst net.IP
		want     netlink.TcAct
	}{
		{"same tenant", remoteA, localA, netlink.TC_ACT_REDIRECT},
		{"other tenant", remoteB, localA, netlink.TC_ACT_SHOT},
		{"unknown source", unknown, localA, netlink.TC_ACT_SHOT},
		{"local source on VXLAN", localA, localDefault, netlink.TC_ACT_SHOT},
		{"infrastructure source", remoteDefault, localA, netlink.TC_ACT_REDIRECT},
		{"infrastructure destination", remoteA, localDefault, netlink.TC_ACT_REDIRECT},
		{"nonlocal destination", remoteA, remoteB, netlink.TC_ACT_OK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Ethernet, IPv4, and an empty UDP datagram.
			packet := make([]byte, 14+20+8)
			packet[12] = 0x08
			packet[14], packet[17], packet[22], packet[23] = 0x45, 28, 64, 17
			copy(packet[26:30], tt.src)
			copy(packet[30:34], tt.dst)
			packet[35], packet[37], packet[39] = 80, 81, 8
			got, _, err := router.TcNodeIngress.Test(packet)
			if err != nil {
				t.Fatal(err)
			}
			if netlink.TcAct(got) != tt.want {
				t.Fatalf("ingress %s -> %s returned %s, want %s", tt.src, tt.dst, netlink.TcAct(got), tt.want)
			}
		})
	}
}

// TestIntegrationTCProgramsShareTcPodIDs proves that a Pod TC program and the
// node router are loaded against the same kernel tc_podIDs map.
//
// This test is intentionally opt-in because it requires eBPF/TC privileges and
// creates temporary Linux interfaces.
//
// Run on a MIsoKube development node with:
//
//	MISOKUBE_EBPF_INTEGRATION=1 go test ./pkg/ebpf/loader -run TestIntegrationTCProgramsShareTcPodIDs -v
func TestIntegrationTCProgramsShareTcPodIDs(t *testing.T) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("set MISOKUBE_EBPF_INTEGRATION=1 to run privileged eBPF integration tests")
	}

	if os.Geteuid() != 0 {
		t.Skip("requires root or equivalent eBPF/TC capabilities")
	}

	podLink := addIntegrationDummy(t, "misokube-pod0")
	nodeLink := addIntegrationDummy(t, "misokube-node0")

	podProgram, err := NewPodPolicy(
		podLink.Attrs().Name,
		"tenant-a",
	)
	if err != nil {
		t.Fatalf("attach Pod TC program: %v", err)
	}

	defer func() {
		if err := podProgram.Close(); err != nil {
			t.Errorf("close Pod TC program: %v", err)
		}
	}()

	nodeProgram, err := NewNodeRouter(
		nodeLink.Attrs().Name,
	)
	if err != nil {
		t.Fatalf("attach node router: %v", err)
	}

	defer func() {
		if err := nodeProgram.Close(); err != nil {
			t.Errorf("close node router: %v", err)
		}
	}()

	requireMIsoKubePodPolicy(t, podLink)
	requireMIsoKubeIngressOnly(
		t,
		nodeLink,
		"misokube_node_ingress",
	)

	podMapID := requireMapID(
		t,
		podProgram.firewall.objs.TcPodIDs,
	)

	nodeMapID := requireMapID(
		t,
		nodeProgram.objs.TcPodIDs,
	)

	podConfigMapID := requireMapID(
		t,
		podProgram.firewall.objs.TcIfaceCfg,
	)

	nodeConfigMapID := requireMapID(
		t,
		nodeProgram.objs.TcIfaceCfg,
	)

	podStatsMapID := requireMapID(
		t,
		podProgram.firewall.objs.TcStats,
	)

	nodeStatsMapID := requireMapID(
		t,
		nodeProgram.objs.TcStats,
	)

	pinned, err := ebpf.LoadPinnedMap(
		tcPodIDsMapPath,
		nil,
	)
	if err != nil {
		t.Fatalf(
			"open pinned tc_podIDs map %s: %v",
			tcPodIDsMapPath,
			err,
		)
	}
	defer pinned.Close()

	pinnedMapID := requireMapID(
		t,
		pinned,
	)

	if podMapID != pinnedMapID {
		t.Fatalf(
			"Pod TC tc_podIDs map ID = %d, pinned map ID = %d",
			podMapID,
			pinnedMapID,
		)
	}

	if nodeMapID != pinnedMapID {
		t.Fatalf(
			"node router tc_podIDs map ID = %d, pinned map ID = %d",
			nodeMapID,
			pinnedMapID,
		)
	}

	if podConfigMapID == nodeConfigMapID {
		t.Fatalf(
			"tc_iface_cfg unexpectedly shared: map ID=%d",
			podConfigMapID,
		)
	}

	if podStatsMapID == nodeStatsMapID {
		t.Fatalf(
			"tc_stats unexpectedly shared: map ID=%d",
			podStatsMapID,
		)
	}

	t.Logf(
		"tc_podIDs shared map ID=%d; private tc_iface_cfg IDs=%d/%d; private tc_stats IDs=%d/%d",
		pinnedMapID,
		podConfigMapID,
		nodeConfigMapID,
		podStatsMapID,
		nodeStatsMapID,
	)

	if err := podProgram.Close(); err != nil {
		t.Fatalf(
			"close Pod TC program: %v",
			err,
		)
	}

	if err := nodeProgram.Close(); err != nil {
		t.Fatalf(
			"close node router: %v",
			err,
		)
	}

	requireNoMIsoKubeFilters(
		t,
		podLink,
	)

	requireNoMIsoKubeFilters(
		t,
		nodeLink,
	)

	requireClsact(
		t,
		podLink,
	)

	requireClsact(
		t,
		nodeLink,
	)
}

func requireMIsoKubePodPolicy(
	t *testing.T,
	link netlink.Link,
) {
	t.Helper()

	requireNamedMIsoKubeFilter(
		t,
		link,
		netlink.HANDLE_MIN_INGRESS,
		"misokube_tc_ingress",
	)

	requireNamedMIsoKubeFilter(
		t,
		link,
		netlink.HANDLE_MIN_EGRESS,
		"misokube_tc_egress",
	)
}

func requireNamedMIsoKubeFilter(
	t *testing.T,
	link netlink.Link,
	parent uint32,
	wantName string,
) {
	t.Helper()

	filters, err := netlink.FilterList(
		link,
		parent,
	)
	if err != nil {
		t.Fatalf(
			"list filters on %s parent %#x: %v",
			link.Attrs().Name,
			parent,
			err,
		)
	}

	found := false

	for _, filter := range filters {
		bpfFilter, ok :=
			filter.(*netlink.BpfFilter)

		if !ok ||
			!strings.HasPrefix(
				bpfFilter.Name,
				"misokube_",
			) {
			continue
		}

		if bpfFilter.Name != wantName {
			t.Fatalf(
				"unexpected MIsoKube filter %q on %s parent %#x",
				bpfFilter.Name,
				link.Attrs().Name,
				parent,
			)
		}

		found = true
	}

	if !found {
		t.Fatalf(
			"MIsoKube filter %q not attached to %s parent %#x",
			wantName,
			link.Attrs().Name,
			parent,
		)
	}
}

func requireMIsoKubeIngressOnly(
	t *testing.T,
	link netlink.Link,
	wantIngressName string,
) {
	t.Helper()

	ingressFilters, err := netlink.FilterList(
		link,
		netlink.HANDLE_MIN_INGRESS,
	)
	if err != nil {
		t.Fatalf(
			"list ingress filters on %s: %v",
			link.Attrs().Name,
			err,
		)
	}

	foundIngress := false

	for _, filter := range ingressFilters {
		bpfFilter, ok :=
			filter.(*netlink.BpfFilter)

		if !ok ||
			!strings.HasPrefix(
				bpfFilter.Name,
				"misokube_",
			) {
			continue
		}

		if bpfFilter.Name != wantIngressName {
			t.Fatalf(
				"unexpected MIsoKube ingress filter %q on %s",
				bpfFilter.Name,
				link.Attrs().Name,
			)
		}

		foundIngress = true
	}

	if !foundIngress {
		t.Fatalf(
			"MIsoKube ingress filter %q not attached to %s",
			wantIngressName,
			link.Attrs().Name,
		)
	}

	egressFilters, err := netlink.FilterList(
		link,
		netlink.HANDLE_MIN_EGRESS,
	)
	if err != nil {
		t.Fatalf(
			"list egress filters on %s: %v",
			link.Attrs().Name,
			err,
		)
	}

	for _, filter := range egressFilters {
		bpfFilter, ok :=
			filter.(*netlink.BpfFilter)

		if !ok {
			continue
		}

		if strings.HasPrefix(
			bpfFilter.Name,
			"misokube_",
		) {
			t.Fatalf(
				"MIsoKube egress filter %q unexpectedly attached to %s",
				bpfFilter.Name,
				link.Attrs().Name,
			)
		}
	}
}

func requireNoMIsoKubeFilters(
	t *testing.T,
	link netlink.Link,
) {
	t.Helper()

	for _, parent := range []uint32{
		netlink.HANDLE_MIN_INGRESS,
		netlink.HANDLE_MIN_EGRESS,
	} {
		filters, err := netlink.FilterList(
			link,
			parent,
		)
		if err != nil {
			t.Fatalf(
				"list filters on %s parent %#x: %v",
				link.Attrs().Name,
				parent,
				err,
			)
		}

		for _, filter := range filters {
			bpfFilter, ok :=
				filter.(*netlink.BpfFilter)

			if !ok {
				continue
			}

			if strings.HasPrefix(
				bpfFilter.Name,
				"misokube_",
			) {
				t.Fatalf(
					"MIsoKube filter %q still attached to %s",
					bpfFilter.Name,
					link.Attrs().Name,
				)
			}
		}
	}
}

func requireClsact(
	t *testing.T,
	link netlink.Link,
) {
	t.Helper()

	qdiscs, err := netlink.QdiscList(link)
	if err != nil {
		t.Fatalf(
			"list qdiscs on %s: %v",
			link.Attrs().Name,
			err,
		)
	}

	for _, qdisc := range qdiscs {
		if qdisc.Type() == "clsact" {
			return
		}
	}

	t.Fatalf(
		"clsact qdisc was removed from %s",
		link.Attrs().Name,
	)
}

func addIntegrationDummy(
	t *testing.T,
	name string,
) netlink.Link {
	t.Helper()

	link := &netlink.Dummy{
		LinkAttrs: netlink.LinkAttrs{
			Name: name,
		},
	}

	if err := netlink.LinkAdd(link); err != nil {
		t.Fatalf(
			"add dummy interface %s: %v",
			name,
			err,
		)
	}

	t.Cleanup(func() {
		_ = netlink.LinkDel(link)
	})

	created, err := netlink.LinkByName(name)
	if err != nil {
		t.Fatalf(
			"lookup created dummy interface %s: %v",
			name,
			err,
		)
	}

	if err := netlink.LinkSetUp(created); err != nil {
		t.Fatalf(
			"set dummy interface %s up: %v",
			name,
			err,
		)
	}

	return created
}

func requireMapID(
	t *testing.T,
	m *ebpf.Map,
) ebpf.MapID {
	t.Helper()

	if m == nil {
		t.Fatal("map is nil")
	}

	info, err := m.Info()
	if err != nil {
		t.Fatalf(
			"read map info: %v",
			err,
		)
	}

	id, ok := info.ID()
	if !ok {
		t.Fatal(
			"kernel did not expose map ID",
		)
	}

	return id
}

// An unchanged pass must succeed even when a kernel map is frozen. A real
// change on that same map must fail and must prevent a healthy readback.
func TestIntegrationPeerVTEPDifferentialUpdates(t *testing.T) {
	if os.Getenv("MISOKUBE_EBPF_INTEGRATION") != "1" {
		t.Skip("set MISOKUBE_EBPF_INTEGRATION=1 to run privileged eBPF integration tests")
	}
	table, err := newPeerVTEPsMap()
	if err != nil {
		t.Fatal(err)
	}
	defer table.Close()
	router := NodeRouter{peerVTEPs: table}
	peers := make(map[netip.Addr][6]byte, peerVTEPsMaxEntries)
	peer := func(i int) netip.Addr { return netip.AddrFrom4([4]byte{10, byte(i >> 8), byte(i), 1}) }
	for i := range peerVTEPsMaxEntries {
		peers[peer(i)] = [6]byte{2, 0, 0, byte(i >> 8), byte(i), 1}
	}
	reconcile := func() {
		t.Helper()
		if err := router.ReplacePeerVTEPs(peers); err != nil {
			t.Fatal(err)
		}
		if err := router.CheckPeerVTEPs(peers); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	// Fill the vacated slot and replace another MAC at full capacity.
	delete(peers, peer(0))
	peers[peer(peerVTEPsMaxEntries)] = [6]byte{2, 0, 0, 1, 0, 2}
	peers[peer(1)] = [6]byte{2, 0, 0, 1, 0, 3}
	reconcile()

	// Reconcile kernel drift even if the caller's desired map didn't change.
	if err := table.Delete(peer(2).As4()); err != nil {
		t.Fatal(err)
	}
	if err := table.Put(peer(3).As4(), [6]byte{}); err != nil {
		t.Fatal(err)
	}
	if err := router.CheckPeerVTEPs(peers); err == nil {
		t.Fatal("accepted missing or incorrect peer")
	}
	reconcile()
	if err := table.Freeze(); err != nil {
		t.Fatal(err)
	}
	reconcile()
	delete(peers, peer(4))
	if err := router.ReplacePeerVTEPs(peers); err == nil {
		t.Fatal("ignored failed revocation on a frozen peer map")
	}
	if err := router.CheckPeerVTEPs(peers); err == nil {
		t.Fatal("accepted stale grant after failed withdrawal")
	}
}
