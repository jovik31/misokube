package ebpfmanager

import (
	"context"
	"errors"
	"net/netip"
	"testing"

	"github/misokube/internal/podnetwork"
	"github/misokube/pkg/ebpf"
	"golang.org/x/sys/unix"
)

func TestRemoteReplacementAtCapacity(t *testing.T) {
	local := netip.MustParseAddr("10.244.1.10")
	retired := netip.MustParseAddr("10.244.2.10")
	next := netip.MustParseAddr("10.244.2.11")
	table := map[netip.Addr]ebpf.PodEndpoint{
		local:   {IP: local, IfIndex: 11, TenantID: "demo"},
		retired: {IP: retired, IfIndex: ebpf.RemotePodIfIndex, TenantID: "demo"},
	}
	deps := newSyncFake().dependencies()
	deps.listEndpoints = func() ([]ebpf.PodEndpoint, error) {
		var rows []ebpf.PodEndpoint
		for _, endpoint := range table {
			rows = append(rows, endpoint)
		}
		return rows, nil
	}
	deps.upsertEndpoint = func(ip netip.Addr, tenant string, idx int) error {
		if _, exists := table[ip]; !exists && len(table) >= 2 {
			return errors.New("test map full")
		}
		table[ip] = ebpf.PodEndpoint{IP: ip, IfIndex: idx, TenantID: tenant}
		return nil
	}
	deps.deleteEndpoint = func(ip netip.Addr) error {
		if ip == local {
			t.Fatal("attempt to remove local owner")
		}
		delete(table, ip)
		return nil
	}
	m := newWithDependencies(deps)
	desired := []RemotePod{{IP: next, PodUID: "remote-new", TenantID: "demo"}}
	for range 2 {
		if err := m.ReconcileRemotePods(context.Background(), desired); err != nil {
			t.Fatal(err)
		}
	}
	if table[local].IfIndex != 11 || table[next].IP != next || len(table) != 2 {
		t.Errorf("replacement did not converge in two passes: %v", table)
	}
}

func TestCapacityFailurePreservesLiveEntries(t *testing.T) {
	f := newSyncFake()
	f.endpoints = []ebpf.PodEndpoint{{IP: netip.MustParseAddr("10.2.1.1"), TenantID: "blue", IfIndex: 11}}
	var desired []RemotePod
	for i := range ebpf.PodEndpointCapacity {
		desired = append(desired, RemotePod{IP: netip.AddrFrom4([4]byte{10, 0, byte(i >> 8), byte(i)}), PodUID: "remote", TenantID: "blue"})
	}
	f.endpoints = append(f.endpoints, ebpf.PodEndpoint{IP: desired[0].IP, TenantID: "blue", IfIndex: ebpf.RemotePodIfIndex})
	m := newWithDependencies(f.dependencies())
	if err := m.ReconcileRemotePods(t.Context(), desired); !errors.Is(err, ErrEndpointCapacity) {
		t.Fatalf("expected capacity error, got %v", err)
	}
	if len(f.upserts)+len(f.deletes) != 0 {
		t.Fatal("overflow should not displace live entries")
	}
}

func TestReconciliationRetriesFailedStaleDelete(t *testing.T) {
	f := newSyncFake()
	stale := netip.MustParseAddr("10.2.2.2")
	f.endpoints = []ebpf.PodEndpoint{{IP: stale, TenantID: "blue", IfIndex: ebpf.RemotePodIfIndex}}
	deps := f.dependencies()
	cleanupErr := errors.New("stale delete failed")
	deps.deleteEndpoint = func(ip netip.Addr) error { return cleanupErr }
	m := newWithDependencies(deps)
	desired := []RemotePod{testRemotePod()}
	if err := m.ReconcileRemotePods(t.Context(), desired); !errors.Is(err, cleanupErr) || len(f.upserts) != 0 {
		t.Fatalf("cleanup err=%v upserts=%v", err, f.upserts)
	}
	m.deps = f.dependencies()
	if err := m.ReconcileRemotePods(t.Context(), desired); err != nil || len(f.upserts) != 1 || len(f.deletes) != 1 || f.deletes[0] != stale {
		t.Fatalf("retry err=%v state=%+v", err, f)
	}
}

func TestRecoverMissingLocalEndpointAtCapacity(t *testing.T) {
	pod := testLocalPod()
	alive := testRemotePod()
	retired := RemotePod{IP: netip.MustParseAddr("10.244.3.22"), PodUID: "retired", TenantID: "tenant-a"}
	other := netip.MustParseAddr("10.244.1.20")
	table := map[netip.Addr]ebpf.PodEndpoint{
		other:      {IP: other, IfIndex: 12, TenantID: "other"},
		alive.IP:   {IP: alive.IP, IfIndex: ebpf.RemotePodIfIndex, TenantID: alive.TenantID},
		retired.IP: {IP: retired.IP, IfIndex: ebpf.RemotePodIfIndex, TenantID: retired.TenantID},
	}
	fake := newFakeDependencies()
	deps := fake.dependencies()
	deps.listEndpoints = func() ([]ebpf.PodEndpoint, error) {
		var rows []ebpf.PodEndpoint
		for _, row := range table {
			rows = append(rows, row)
		}
		return rows, nil
	}
	deps.upsertEndpoint = func(ip netip.Addr, tenant string, idx int) error {
		if _, exists := table[ip]; !exists && len(table) >= 3 {
			return unix.E2BIG
		}
		table[ip] = ebpf.PodEndpoint{IP: ip, IfIndex: idx, TenantID: tenant}
		return nil
	}
	deps.deleteEndpoint = func(ip netip.Addr) error {
		if ip != retired.IP {
			t.Fatalf("evicted a live owner %s", ip)
		}
		delete(table, ip)
		return nil
	}
	m := newWithDependencies(deps)
	ctx := t.Context()
	if err := m.RecoverLocalPod(ctx, pod); !errors.Is(err, podnetwork.ErrLocalEndpointPending) {
		t.Fatalf("missing reservation: %v", err)
	}
	if err := m.ReconcileRemotePods(ctx, []RemotePod{alive, retired}); !errors.Is(err, ErrEndpointCapacity) {
		t.Fatalf("expected genuine overflow: %v", err)
	}
	if len(m.LocalServicePods()) != 0 || fake.program.closeCalls != 0 {
		t.Fatal("pending local owner granted service access or lost its TC attachment")
	}
	collision := RemotePod{IP: pod.IP, PodUID: "other", TenantID: "other"}
	if err := m.ReconcileRemotePods(ctx, []RemotePod{collision}); !errors.Is(err, ErrRemotePodConflict) || len(table) != 3 {
		t.Fatalf("pending local ownership was not protected: %v", err)
	}
	if err := m.ReconcileRemotePods(ctx, []RemotePod{alive}); err != nil {
		t.Fatal(err)
	}
	if len(m.LocalServicePods()) != 1 || table[pod.IP].IfIndex != pod.HostVethIfIndex ||
		table[other].IfIndex != 12 || table[alive.IP].IfIndex != ebpf.RemotePodIfIndex || fake.attachCalls != 1 {
		t.Fatalf("unexpected owner state after retry: %+v", table)
	}
}

func TestDeleteCancelsPendingRecoveryWithoutRepublication(t *testing.T) {
	fake := newFakeDependencies()
	fake.upsertErr = unix.ENOSPC
	deps := fake.dependencies()
	deps.listEndpoints = func() ([]ebpf.PodEndpoint, error) { return nil, nil }
	m := newWithDependencies(deps)
	pod := testLocalPod()
	ctx := t.Context()
	if err := m.RecoverLocalPod(ctx, pod); !errors.Is(err, podnetwork.ErrLocalEndpointPending) {
		t.Fatalf("expected pending endpoint: %v", err)
	}
	if err := m.DeleteLocalPod(ctx, pod.IP); err != nil {
		t.Fatal(err)
	}
	if err := m.ReconcileRemotePods(ctx, nil); err != nil || fake.upsertCalls != 1 || fake.program.closeCalls != 1 {
		t.Fatalf("DEL failed to cancel pending recovery: %v %+v", err, fake)
	}
	// A new ADD, unlike recovery, must roll back and leave no reservation.
	if err := m.AddLocalPod(ctx, pod); !errors.Is(err, ErrEndpointCapacity) ||
		errors.Is(err, podnetwork.ErrLocalEndpointPending) || fake.program.closeCalls != 2 || len(m.local) != 0 {
		t.Fatalf("new ADD retained a pending owner: %v", err)
	}
}
