//go:build misokube_test_bpffs

package ebpfmanager

import (
	"errors"
	"net/netip"
	"os"
	"strconv"
	"testing"

	"github/misokube/pkg/ebpf"
)

// This test owns the full endpoint map in the isolated integration volume.
// Never target the production pin root.
func TestIntegrationReplaceAtCapacity(t *testing.T) {
	if os.Getenv(ebpfIntegrationEnv) != "1" || os.Geteuid() != 0 {
		t.Skip("requires isolated eBPF test container")
	}
	local := netip.MustParseAddr("198.19.1.1")
	if err := ebpf.UpsertPodEndpoint(local, "blue", 42); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := ebpf.DeletePodEndpoint(local); err != nil {
			t.Error(err)
		}
	}()
	desired := make([]RemotePod, ebpf.PodEndpointCapacity-1)
	for i := range desired {
		desired[i] = RemotePod{IP: netip.AddrFrom4([4]byte{198, 18, byte(i >> 8), byte(i)}), PodUID: strconv.Itoa(i), TenantID: "blue"}
	}
	ctx := t.Context()
	manager := New()
	defer func() {
		if err := manager.ReconcileRemotePods(ctx, nil); err != nil {
			t.Error(err)
		}
	}()
	if err := manager.ReconcileRemotePods(ctx, desired); err != nil {
		t.Fatal(err)
	}
	replacement := RemotePod{IP: netip.MustParseAddr("198.19.1.2"), PodUID: "replacement", TenantID: "blue"}
	if err := manager.UpsertRemotePod(ctx, replacement); !errors.Is(err, ErrEndpointCapacity) {
		t.Fatalf("expected kernel capacity error, got %v", err)
	}
	if err := manager.ReconcileRemotePods(ctx, append(desired, replacement)); !errors.Is(err, ErrEndpointCapacity) {
		t.Fatalf("expected real overflow, got %v", err)
	}
	retired := desired[0].IP
	desired[0] = replacement
	restarted := New()
	if err := restarted.ReconcileRemotePods(ctx, desired); err != nil {
		t.Fatal(err)
	}
	requirePinnedPodEndpoint(t, local, "blue", 42)
	requirePinnedPodEndpointMissing(t, retired)
	requirePinnedPodEndpoint(t, replacement.IP, "blue", ebpf.RemotePodIfIndex)
	requirePinnedPodEndpoint(t, desired[1].IP, "blue", ebpf.RemotePodIfIndex)
	t.Logf("kernel rejected overflow, then replaced a stale remote endpoint at %d slots and preserved local ownership", ebpf.PodEndpointCapacity)
}
