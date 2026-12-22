package podnetwork

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github/misokube/internal/nodeipam"
	"github/misokube/pkg/network"
)

func TestAddPod(t *testing.T) {
	allocation := testAllocation()
	ipam := &fakeNodeIPAM{allocation: allocation}
	network := &fakeNetwork{
		veth: network.Veth{
			HostName:    "veth1234",
			HostIfIndex: 42,
		},
	}
	datapath := &fakeDatapath{}

	configurator := newTestConfigurator(t, ipam, network, datapath)

	result, err := configurator.AddPod(context.Background(), testRequest())
	if err != nil {
		t.Fatal(err)
	}

	if result.IP != allocation.IP {
		t.Fatalf("got IP %s, want %s", result.IP, allocation.IP)
	}
	if result.Gateway != podLinkGateway {
		t.Fatalf("got gateway %s, want %s", result.Gateway, podLinkGateway)
	}
	if result.HostVethName != "veth1234" {
		t.Fatalf("got host veth %q, want veth1234", result.HostVethName)
	}
	if result.HostVethIfIndex != 42 {
		t.Fatalf("got host veth ifindex %d, want 42", result.HostVethIfIndex)
	}

	if ipam.allocateCalls != 1 {
		t.Fatalf("Allocate called %d times, want 1", ipam.allocateCalls)
	}
	if network.setupCalls != 1 {
		t.Fatalf("Setup called %d times, want 1", network.setupCalls)
	}
	if datapath.addCalls != 1 {
		t.Fatalf("AddLocalPod called %d times, want 1", datapath.addCalls)
	}

	if datapath.addedPod.IP != allocation.IP {
		t.Fatalf("datapath got IP %s, want %s", datapath.addedPod.IP, allocation.IP)
	}
	if datapath.addedPod.HostVethIfIndex != 42 {
		t.Fatalf("datapath got ifindex %d, want 42", datapath.addedPod.HostVethIfIndex)
	}
}

func TestAddPodRejectsRepeatedAttachmentWithoutChangingOwnership(t *testing.T) {
	ipam := &fakeNodeIPAM{allocation: testAllocation()}
	networkOps := &fakeNetwork{veth: network.Veth{HostName: "veth1234", HostIfIndex: 42}}
	datapath := &fakeDatapath{}
	configurator := newTestConfigurator(t, ipam, networkOps, datapath)
	ctx := context.Background()

	if _, err := configurator.AddPod(ctx, testRequest()); err != nil {
		t.Fatal(err)
	}
	if _, err := configurator.AddPod(ctx, testRequest()); err == nil {
		t.Fatal("expected repeated ADD to fail")
	}
	if !ipam.hasOwner || ipam.releaseCalls != 0 || ipam.allocateCalls != 1 {
		t.Fatal("repeated ADD changed the original allocation")
	}
	if networkOps.setupCalls != 1 || networkOps.removeCalls != 0 || datapath.addCalls != 1 {
		t.Fatal("repeated ADD changed the original attachment")
	}
}

func TestAddPodRollsBackIPAMWhenNetworkFails(t *testing.T) {
	ipam := &fakeNodeIPAM{allocation: testAllocation()}
	network := &fakeNetwork{setupErr: errors.New("setup failed")}
	datapath := &fakeDatapath{}

	configurator := newTestConfigurator(t, ipam, network, datapath)

	_, err := configurator.AddPod(context.Background(), testRequest())
	if err == nil {
		t.Fatal("expected ADD error")
	}

	if ipam.releaseCalls != 1 {
		t.Fatalf("Release called %d times, want 1", ipam.releaseCalls)
	}
	if datapath.addCalls != 0 {
		t.Fatalf("AddLocalPod called %d times, want 0", datapath.addCalls)
	}
}

func TestAddPodRollsBackNetworkAndIPAMWhenDatapathFails(t *testing.T) {
	ipam := &fakeNodeIPAM{allocation: testAllocation()}
	network := &fakeNetwork{
		veth: network.Veth{
			HostName:    "veth1234",
			HostIfIndex: 42,
		},
	}
	datapath := &fakeDatapath{addErr: errors.New("datapath failed")}

	configurator := newTestConfigurator(t, ipam, network, datapath)

	_, err := configurator.AddPod(context.Background(), testRequest())
	if err == nil {
		t.Fatal("expected ADD error")
	}

	if network.removeCalls != 1 || network.removedVeth != network.veth {
		t.Fatalf("rollback removed %+v in %d calls, want %+v in one call", network.removedVeth, network.removeCalls, network.veth)
	}
	if ipam.releaseCalls != 1 {
		t.Fatalf("Release called %d times, want 1", ipam.releaseCalls)
	}
}

func TestAddPodKeepsAllocationWhenVethCleanupFails(t *testing.T) {
	cleanupErr := errors.New("veth deletion failed")
	datapathErr := errors.New("datapath setup failed")
	for _, test := range []struct {
		name        string
		setupErr    error
		datapathErr error
	}{
		{name: "setup rollback", setupErr: errors.Join(network.ErrVethCleanupIncomplete, cleanupErr)},
		{name: "datapath rollback", datapathErr: datapathErr},
	} {
		t.Run(test.name, func(t *testing.T) {
			ipam := &fakeNodeIPAM{allocation: testAllocation()}
			veth := network.Veth{HostName: "veth1234", HostIfIndex: 42}
			networkOps := &fakeNetwork{
				veth: veth, setupErr: test.setupErr, removeErr: cleanupErr,
				vethByIP: map[netip.Addr]network.Veth{ipam.allocation.IP: veth},
			}
			configurator := newTestConfigurator(t, ipam, networkOps, &fakeDatapath{addErr: test.datapathErr})
			ctx := context.Background()

			_, err := configurator.AddPod(ctx, testRequest())
			if !errors.Is(err, cleanupErr) || (test.datapathErr != nil && !errors.Is(err, test.datapathErr)) {
				t.Fatalf("ADD returned %v, want setup and cleanup failures", err)
			}
			if !ipam.hasOwner || ipam.releaseCalls != 0 {
				t.Fatal("failed cleanup released the address")
			}
			networkOps.removeErr = nil
			if err := configurator.DelPod(ctx, testRequest()); err != nil {
				t.Fatal(err)
			}
			if ipam.hasOwner || ipam.retireCalls != 1 || ipam.releaseCalls != 0 {
				t.Fatal("DEL did not retire the address after cleanup recovered")
			}
		})
	}
}

func TestDelPod(t *testing.T) {
	allocation := testAllocation()
	ipam := &fakeNodeIPAM{
		allocation: allocation,
		hasOwner:   true,
	}
	network := &fakeNetwork{}
	datapath := &fakeDatapath{}

	configurator := newTestConfigurator(t, ipam, network, datapath)

	if err := configurator.DelPod(context.Background(), testRequest()); err != nil {
		t.Fatal(err)
	}

	if datapath.deleteCalls != 1 {
		t.Fatalf("DeleteLocalPod called %d times, want 1", datapath.deleteCalls)
	}
	if datapath.deletedIP != allocation.IP {
		t.Fatalf("datapath deleted IP %s, want %s", datapath.deletedIP, allocation.IP)
	}
	if network.deleteCalls != 1 {
		t.Fatalf("Delete called %d times, want 1", network.deleteCalls)
	}
	if ipam.retireCalls != 1 || ipam.releaseCalls != 0 {
		t.Fatal("DEL must retire the address without immediately releasing it")
	}
}

func TestDelPodUnknownOwnerIsIdempotent(t *testing.T) {
	ipam := &fakeNodeIPAM{}
	network := &fakeNetwork{}
	datapath := &fakeDatapath{}

	configurator := newTestConfigurator(t, ipam, network, datapath)

	if err := configurator.DelPod(context.Background(), testRequest()); err != nil {
		t.Fatal(err)
	}

	if datapath.deleteCalls != 0 || network.deleteCalls != 0 || ipam.releaseCalls != 0 || ipam.retireCalls != 0 {
		t.Fatal("DEL changed state for an unknown owner")
	}
}

func TestDelPodKeepsAllocationWhenCleanupFails(t *testing.T) {
	allocation := testAllocation()
	ipam := &fakeNodeIPAM{
		allocation: allocation,
		hasOwner:   true,
	}
	cleanupErr := errors.New("delete failed")
	veth := network.Veth{HostName: "veth1234", HostIfIndex: 42}
	networkOps := &fakeNetwork{
		removeErr: cleanupErr,
		vethByIP:  map[netip.Addr]network.Veth{allocation.IP: veth},
	}
	datapath := &fakeDatapath{}

	configurator := newTestConfigurator(t, ipam, networkOps, datapath)
	req := testRequest()
	req.NetNS = ""

	if err := configurator.DelPod(context.Background(), req); !errors.Is(err, cleanupErr) {
		t.Fatalf("DEL returned %v, want veth removal failure", err)
	}
	if networkOps.removeCalls != 1 || networkOps.removedVeth != veth || networkOps.deleteCalls != 0 {
		t.Fatal("DEL did not remove the surviving host veth directly")
	}
	if datapath.deleteCalls != 0 || ipam.retireCalls != 0 || ipam.releaseCalls != 0 || !ipam.hasOwner {
		t.Fatal("failed veth removal cleared datapath state or retired the address")
	}
	networkOps.removeErr = nil
	if err := configurator.DelPod(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if datapath.deleteCalls != 1 || ipam.retireCalls != 1 || ipam.releaseCalls != 0 || ipam.hasOwner {
		t.Fatal("retry did not clear datapath state and retire the address")
	}
}

func TestDelPodKeepsAllocationUntilConnectionsArePurged(t *testing.T) {
	ipam := &fakeNodeIPAM{allocation: testAllocation(), hasOwner: true}
	connectionError := errors.New("conntrack purge failed")
	network := &fakeNetwork{purgeErr: connectionError}
	configurator := newTestConfigurator(t, ipam, network, &fakeDatapath{})
	if err := configurator.DelPod(context.Background(), testRequest()); !errors.Is(err, connectionError) {
		t.Fatalf("DEL returned %v, want conntrack purge failure", err)
	}
	if ipam.releaseCalls != 0 || ipam.retireCalls != 0 || !ipam.hasOwner {
		t.Fatal("address was released before the conntrack purge succeeded")
	}
	network.purgeErr = nil
	if err := configurator.DelPod(context.Background(), testRequest()); err != nil {
		t.Fatal(err)
	}
	if ipam.retireCalls != 1 || ipam.releaseCalls != 0 || ipam.hasOwner {
		t.Fatal("retry did not retire the address after purging conntrack")
	}
}

func TestDelPodAllowsEmptyNetNS(t *testing.T) {
	allocation := testAllocation()
	ipam := &fakeNodeIPAM{
		allocation: allocation,
		hasOwner:   true,
	}
	network := &fakeNetwork{}
	datapath := &fakeDatapath{}

	configurator := newTestConfigurator(t, ipam, network, datapath)

	req := testRequest()
	req.NetNS = ""

	if err := configurator.DelPod(context.Background(), req); err != nil {
		t.Fatal(err)
	}

	if network.lastDeleteNetNS != "" {
		t.Fatalf("Delete got netns %q, want empty", network.lastDeleteNetNS)
	}
}

func TestCheckPod(t *testing.T) {
	allocation := testAllocation()
	ipam := &fakeNodeIPAM{
		allocation: allocation,
		hasOwner:   true,
	}
	network := &fakeNetwork{}
	datapath := &fakeDatapath{}

	configurator := newTestConfigurator(t, ipam, network, datapath)

	if err := configurator.CheckPod(context.Background(), testRequest()); err != nil {
		t.Fatal(err)
	}

	if network.checkCalls != 1 {
		t.Fatalf("Check called %d times, want 1", network.checkCalls)
	}
	if network.lastCheckIP != allocation.IP {
		t.Fatalf("Check got IP %s, want %s", network.lastCheckIP, allocation.IP)
	}
}

func TestCheckPodRequiresAllocation(t *testing.T) {
	ipam := &fakeNodeIPAM{}
	network := &fakeNetwork{}
	datapath := &fakeDatapath{}

	configurator := newTestConfigurator(t, ipam, network, datapath)

	err := configurator.CheckPod(context.Background(), testRequest())
	if !errors.Is(err, ErrAllocationMissing) {
		t.Fatalf("expected ErrAllocationMissing, got %v", err)
	}

	if network.checkCalls != 0 {
		t.Fatalf("Check called %d times, want 0", network.checkCalls)
	}
}

func newTestConfigurator(
	t *testing.T,
	ipam nodeIPAM,
	network networkOps,
	datapath localDatapath,
) *Configurator {
	t.Helper()

	configurator, err := New(
		ipam,
		network,
		datapath,
		1500,
	)
	if err != nil {
		t.Fatal(err)
	}

	return configurator
}

func testRequest() Request {
	return Request{
		ContainerID: "container-a",
		NetNS:       "/var/run/netns/test",
		IfName:      "eth0",
		PodUID:      "pod-a",
		TenantID:    "tenant-a",
	}
}

func testAllocation() nodeipam.Allocation {
	return nodeipam.Allocation{
		IP: netip.MustParseAddr("10.244.0.7"),
		Owner: nodeipam.Owner{
			ContainerID: "container-a",
			IfName:      "eth0",
		},
		PodUID:   "pod-a",
		TenantID: "tenant-a",
	}
}

type fakeNodeIPAM struct {
	allocation  nodeipam.Allocation
	allocations []nodeipam.Allocation
	hasOwner    bool

	allocateErr error
	releaseErr  error
	retireErr   error

	allocateCalls int
	releaseCalls  int
	retireCalls   int
}

func (f *fakeNodeIPAM) Allocate(
	_ context.Context,
	_ nodeipam.Request,
) (nodeipam.Allocation, error) {
	f.allocateCalls++
	if f.allocateErr != nil {
		return nodeipam.Allocation{}, f.allocateErr
	}
	f.hasOwner = true
	return f.allocation, nil
}

func (f *fakeNodeIPAM) Release(_ context.Context, _ nodeipam.Owner) error {
	f.releaseCalls++
	if f.releaseErr != nil {
		return f.releaseErr
	}
	f.hasOwner = false
	return nil
}

func (f *fakeNodeIPAM) Retire(_ context.Context, _ nodeipam.Owner) error {
	if f.retireErr != nil {
		return f.retireErr
	}
	f.retireCalls++
	f.hasOwner = false
	return nil
}

func (f *fakeNodeIPAM) Get(_ nodeipam.Owner) (nodeipam.Allocation, bool) {
	return f.allocation, f.hasOwner
}

func (f *fakeNodeIPAM) List() []nodeipam.Allocation {
	return append([]nodeipam.Allocation(nil), f.allocations...)
}

type fakeNetwork struct {
	veth network.Veth

	setupErr  error
	removeErr error
	purgeErr  error
	checkErr  error
	findErr   error

	vethByIP map[netip.Addr]network.Veth

	setupCalls  int
	deleteCalls int
	removeCalls int
	checkCalls  int

	lastDeleteNetNS string
	lastCheckIP     netip.Addr
	removedVeth     network.Veth
}

func (f *fakeNetwork) SetupVeth(
	_, _ string,
	_, _ netip.Addr,
	_ int,
) (network.Veth, error) {
	f.setupCalls++
	if f.setupErr != nil {
		return network.Veth{}, f.setupErr
	}
	return f.veth, nil
}

func (f *fakeNetwork) DeleteVeth(netnsPath, _ string) error {
	f.deleteCalls++
	f.lastDeleteNetNS = netnsPath
	return nil
}

func (f *fakeNetwork) RemovePodVeth(veth network.Veth) error {
	f.removeCalls++
	f.removedVeth = veth
	return f.removeErr
}

func (f *fakeNetwork) CheckVeth(_, _ string, podIP netip.Addr) error {
	f.checkCalls++
	f.lastCheckIP = podIP
	return f.checkErr
}

func (f *fakeNetwork) FindPodVeth(ip netip.Addr) (network.Veth, error) {
	if f.findErr != nil {
		return network.Veth{}, f.findErr
	}
	veth, ok := f.vethByIP[ip]
	if !ok {
		return network.Veth{}, network.ErrPodVethNotFound
	}
	return veth, nil
}

func (f *fakeNetwork) InspectPodVeth(ip netip.Addr) (network.Veth, error) {
	return f.FindPodVeth(ip)
}

func (f *fakeNetwork) PurgePodConnections(netip.Addr) error { return f.purgeErr }
func (f *fakeNetwork) DisablePodVeth(network.Veth) error    { return nil }

type fakeDatapath struct {
	addErr     error
	deleteErr  error
	recoverErr error

	addCalls     int
	deleteCalls  int
	recoverCalls int

	addedPod     LocalPod
	recoveredPod LocalPod
	deletedIP    netip.Addr
}

func (f *fakeDatapath) AddLocalPod(_ context.Context, pod LocalPod) error {
	f.addCalls++
	f.addedPod = pod
	return f.addErr
}

func (f *fakeDatapath) DeleteLocalPod(_ context.Context, ip netip.Addr) error {
	f.deleteCalls++
	f.deletedIP = ip
	return f.deleteErr
}

func (f *fakeDatapath) RecoverLocalPod(_ context.Context, pod LocalPod) error {
	f.recoverCalls++
	f.recoveredPod = pod
	return f.recoverErr
}
