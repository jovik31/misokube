package podnetwork

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github/misokube/internal/nodeipam"
	"github/misokube/pkg/network"
)

func TestRecover(t *testing.T) {
	ipam := &fakeNodeIPAM{
		allocations: []nodeipam.Allocation{
			{
				IP:       netip.MustParseAddr("10.244.1.10"),
				PodUID:   "pod-a",
				TenantID: "tenant-a",
			},
		},
	}
	networkOps := &fakeNetwork{
		vethByIP: map[netip.Addr]network.Veth{
			netip.MustParseAddr("10.244.1.10"): {
				HostName:    "veth-a",
				HostIfIndex: 42,
			},
		},
	}
	datapath := &fakeDatapath{}

	configurator := newTestConfigurator(t, ipam, networkOps, datapath)

	stats, err := configurator.Recover(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	if stats.Recovered != 1 || stats.MissingVeth != 0 {
		t.Fatalf("stats = %+v", stats)
	}
	if datapath.recoverCalls != 1 {
		t.Fatalf("RecoverLocalPod called %d times, want 1", datapath.recoverCalls)
	}

	got := datapath.recoveredPod
	if got.IP != netip.MustParseAddr("10.244.1.10") ||
		got.PodUID != "pod-a" ||
		got.TenantID != "tenant-a" ||
		got.HostVethName != "veth-a" ||
		got.HostVethIfIndex != 42 {
		t.Fatalf("recovered Pod = %+v", got)
	}
}

func TestRecoverSkipsMissingVeth(t *testing.T) {
	ipam := &fakeNodeIPAM{
		allocations: []nodeipam.Allocation{
			{
				IP:       netip.MustParseAddr("10.244.1.10"),
				PodUID:   "pod-a",
				TenantID: "tenant-a",
			},
		},
	}
	networkOps := &fakeNetwork{findErr: network.ErrPodVethNotFound}
	datapath := &fakeDatapath{}

	configurator := newTestConfigurator(t, ipam, networkOps, datapath)

	stats, err := configurator.Recover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Recovered != 0 || stats.MissingVeth != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	if datapath.recoverCalls != 0 {
		t.Fatalf("RecoverLocalPod called %d times, want 0", datapath.recoverCalls)
	}
}

func TestRecoverReturnsVethDiscoveryError(t *testing.T) {
	wantErr := errors.New("route lookup failed")
	ipam := &fakeNodeIPAM{
		allocations: []nodeipam.Allocation{
			{
				IP:       netip.MustParseAddr("10.244.1.10"),
				PodUID:   "pod-a",
				TenantID: "tenant-a",
			},
		},
	}

	configurator := newTestConfigurator(
		t,
		ipam,
		&fakeNetwork{findErr: wantErr},
		&fakeDatapath{},
	)

	_, err := configurator.Recover(context.Background())
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want wrapped %v", err, wantErr)
	}
}

func TestRecoverReturnsDatapathError(t *testing.T) {
	wantErr := errors.New("recover failed")
	ipam := &fakeNodeIPAM{
		allocations: []nodeipam.Allocation{
			{
				IP:       netip.MustParseAddr("10.244.1.10"),
				PodUID:   "pod-a",
				TenantID: "tenant-a",
			},
		},
	}
	networkOps := &fakeNetwork{
		vethByIP: map[netip.Addr]network.Veth{
			netip.MustParseAddr("10.244.1.10"): {
				HostName:    "veth-a",
				HostIfIndex: 42,
			},
		},
	}
	datapath := &fakeDatapath{recoverErr: wantErr}

	configurator := newTestConfigurator(t, ipam, networkOps, datapath)

	_, err := configurator.Recover(context.Background())
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want wrapped %v", err, wantErr)
	}
}

func TestRecoverContinuesDiscoveryWhenLocalEndpointsAwaitSpace(t *testing.T) {
	first, second := testAllocation(), testAllocation()
	second.IP = first.IP.Next()
	second.PodUID = "other"
	second.Owner.ContainerID = "other"
	ipam := &fakeNodeIPAM{allocations: []nodeipam.Allocation{first, second}}
	ops := &fakeNetwork{vethByIP: map[netip.Addr]network.Veth{
		first.IP:  {HostName: "veth-a", HostIfIndex: 41},
		second.IP: {HostName: "veth-b", HostIfIndex: 42},
	}}
	datapath := &fakeDatapath{recoverErr: ErrLocalEndpointPending}
	stats, err := newTestConfigurator(t, ipam, ops, datapath).Recover(t.Context())
	if err != nil || stats != (RecoveryStats{Pending: 2}) || datapath.recoverCalls != 2 {
		t.Fatalf("expected both owners reserved, got %+v err=%v", stats, err)
	}
}

func TestRecoverHonorsCanceledContext(t *testing.T) {
	ipam := &fakeNodeIPAM{
		allocations: []nodeipam.Allocation{
			{
				IP:       netip.MustParseAddr("10.244.1.10"),
				PodUID:   "pod-a",
				TenantID: "tenant-a",
			},
		},
	}
	configurator := newTestConfigurator(
		t,
		ipam,
		&fakeNetwork{},
		&fakeDatapath{},
	)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := configurator.Recover(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func TestRetireOrphanRechecksIdentityAndKeepsAmbiguousLinks(t *testing.T) {
	a := testAllocation()
	ipam := &fakeNodeIPAM{allocation: a, hasOwner: true}
	ops := &fakeNetwork{vethByIP: map[netip.Addr]network.Veth{a.IP: {HostName: "veth", HostIfIndex: 5}}}
	datapath := &fakeDatapath{}
	c := newTestConfigurator(t, ipam, ops, datapath)
	stale := a
	stale.PodUID = "previous"
	if err := c.RetireOrphan(t.Context(), stale, true); err == nil {
		t.Fatal("retired an attachment after ownership changed")
	}
	if err := c.RetireOrphan(t.Context(), a, false); err == nil {
		t.Fatal("runtime omission alone deleted a surviving link")
	}
	if ops.removeCalls != 0 || datapath.deleteCalls != 0 || !ipam.hasOwner {
		t.Fatal("ambiguous owner was changed")
	}
	ambiguous := errors.New("managed veth has no unique Pod route")
	ops.findErr = ambiguous
	for _, operator := range []bool{false, true} {
		if err := c.RetireOrphan(t.Context(), a, operator); !errors.Is(err, ambiguous) {
			t.Fatalf("ambiguous managed link returned %v", err)
		}
		if ops.deleteCalls != 0 || ops.removeCalls != 0 || datapath.deleteCalls != 0 || !ipam.hasOwner {
			t.Fatal("route loss detached a program or released the allocation")
		}
	}
}

func TestOrphanCleanupNeverBypassesRetirement(t *testing.T) {
	for _, step := range []string{"veth", "datapath", "conntrack", "retirement"} {
		t.Run(step, func(t *testing.T) {
			a := testAllocation()
			ipam := &fakeNodeIPAM{allocation: a, hasOwner: true}
			ops := &fakeNetwork{}
			datapath := &fakeDatapath{}
			c := newTestConfigurator(t, ipam, ops, datapath)
			failure := errors.New("injected cleanup failure")
			switch step {
			case "veth":
				ops.vethByIP = map[netip.Addr]network.Veth{a.IP: {HostName: "veth", HostIfIndex: 5}}
				ops.removeErr = failure
			case "datapath":
				datapath.deleteErr = failure
			case "conntrack":
				ops.purgeErr = failure
			case "retirement":
				ipam.retireErr = failure
			}
			if err := c.RetireOrphan(t.Context(), a, step == "veth"); !errors.Is(err, failure) {
				t.Fatalf("cleanup returned %v", err)
			}
			if ipam.releaseCalls != 0 || !ipam.hasOwner || (step == "veth" && datapath.deleteCalls != 0) {
				t.Fatal("failed cleanup advanced past the failing step")
			}
			ops.removeErr, ops.purgeErr, datapath.deleteErr, ipam.retireErr = nil, nil, nil, nil
			for range 2 {
				if err := c.RetireOrphan(t.Context(), a, step == "veth"); err != nil {
					t.Fatal(err)
				}
			}
			if ipam.releaseCalls != 0 || ipam.hasOwner || ipam.retireCalls != 1 {
				t.Fatal("cleanup failed to retire exactly once")
			}
		})
	}
}
