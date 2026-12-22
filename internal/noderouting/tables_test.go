package noderouting

import (
	"errors"
	"maps"
	"net/netip"
	"slices"
	"testing"

	"github/misokube/pkg/network"
)

func routingFixture(t *testing.T) (*Routing, *fakeNetwork, []RemoteNode) {
	t.Helper()
	n := newFakeNetwork(t)
	r := &Routing{
		network:           n,
		local:             &LocalNode{IfIndex: 17},
		config:            Config{ServiceReplies: true, VNI: DefaultVNI},
		program:           &fakeProgram{},
		checkVXLANIfIndex: func(int) error { return nil },
	}
	peers := []RemoteNode{
		{Name: "one", PodCIDR: netip.MustParsePrefix("10.244.1.0/24"), VTEPIP: netip.MustParseAddr("10.244.1.1"),
			UnderlayIP: netip.MustParseAddr("172.18.0.2"), VTEPMAC: mustMAC(t, "02:00:00:00:00:01")},
		{Name: "two", PodCIDR: netip.MustParsePrefix("10.244.2.0/24"), VTEPIP: netip.MustParseAddr("10.244.2.1"),
			UnderlayIP: netip.MustParseAddr("172.18.0.3"), VTEPMAC: mustMAC(t, "02:00:00:00:00:02")},
	}
	if err := r.ReconcileRemoteNodes(t.Context(), peers); err != nil {
		t.Fatal(err)
	}
	n.calls = nil
	return r, n, peers
}

func TestReconcileWritesOnlyChangedEntries(t *testing.T) {
	r, n, peers := routingFixture(t)
	reconcile := func(want ...string) {
		t.Helper()
		n.calls = nil
		if err := r.ReconcileRemoteNodes(t.Context(), peers); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(n.calls, want) {
			t.Fatalf("netlink writes %v, want %v", n.calls, want)
		}
		if err := r.CheckLocal(); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	peers = []RemoteNode{peers[1], peers[0], peers[1]}
	reconcile()
	peers = peers[:2]
	peers[1].UnderlayIP = netip.MustParseAddr("172.18.0.4")
	reconcile("set-fdb")
	peers[1].VTEPMAC[5] = 3
	reconcile("set-fdb", "set-neighbor", "delete-fdb")
	reconcile()

	// Drift in the kernel must be repaired even with no informer changes.
	n.routes[0].OnLink = false
	reconcile("replace-route")
	n.routes[0].HasOverride = true
	reconcile("replace-route")
	n.fdb[0].VNI = DefaultVNI
	reconcile()
	n.fdb[0].VNI++
	reconcile("set-fdb")
	n.routes[0].Gateway = peers[0].VTEPIP
	reconcile("replace-route")
	n.neighbors[0].MAC[5] = 50
	reconcile("set-neighbor")
	n.neighbors[0].Dynamic = true
	// The first peer's replacement MAC moved its FDB row to the end.
	n.fdb[1].Dynamic = true
	reconcile("set-fdb", "set-neighbor")
	n.fdb[0].RemoteIP = netip.MustParseAddr("192.0.2.73")
	reconcile("set-fdb")
	n.routes = n.routes[1:]
	n.neighbors = n.neighbors[1:]
	n.fdb = n.fdb[:1]
	reconcile("set-fdb", "set-neighbor", "replace-route")

	local := network.Route{IfIndex: 17, Prefix: netip.MustParsePrefix("10.244.0.1/32")}
	n.routes = append(n.routes, local)
	peers = peers[:1]
	reconcile("delete-route", "delete-neighbor", "delete-fdb")
	reconcile()
	if !slices.Contains(n.routes, local) {
		t.Fatal("swept a directly connected local route")
	}
}

func TestReconcileRejectsAmbiguousPeersAndDumps(t *testing.T) {
	for _, name := range []string{"same name", "same VTEP", "same MAC", "duplicate route", "duplicate neighbor", "duplicate FDB", "wrong interface"} {
		t.Run(name, func(t *testing.T) {
			r, n, peers := routingFixture(t)
			before := maps.Clone(r.peers)
			switch name {
			case "same name":
				peers[0].Name = peers[1].Name
			case "same VTEP":
				peers[0].PodCIDR, peers[0].VTEPIP = peers[1].PodCIDR, peers[1].VTEPIP
			case "same MAC":
				peers[0].VTEPMAC = peers[1].VTEPMAC
			case "duplicate route":
				n.routes = append(n.routes, n.routes[0])
			case "duplicate neighbor":
				n.neighbors = append(n.neighbors, n.neighbors[0])
			case "duplicate FDB":
				duplicate := n.fdb[0]
				duplicate.RemoteIP = netip.MustParseAddr("192.0.2.73")
				n.fdb = append(n.fdb, duplicate)
			case "wrong interface":
				n.fdb[0].IfIndex++
			}
			if err := r.ReconcileRemoteNodes(t.Context(), peers); err == nil || r.CheckAttachment() == nil {
				t.Fatal("accepted ambiguous state")
			}
			if len(n.calls) != 0 || !maps.Equal(r.program.(*fakeProgram).peers, before) {
				t.Fatal("mutated tables before validation completed")
			}
		})
	}
}

type incompleteTables struct {
	*fakeNetwork
	listError error
}

func (n *incompleteTables) ListFDB(i int) ([]network.FDBEntry, error) {
	if n.listError != nil {
		return nil, n.listError
	}
	return n.fakeNetwork.ListFDB(i)
}

// Simulate successful netlink acknowledgements with no kernel changes.
func (*incompleteTables) ReplaceRoute(network.Route) error { return nil }
func (*incompleteTables) DeleteFDB(network.FDBEntry) error { return nil }

func TestReconcileRequiresCompleteReadAndVerifiedRepairs(t *testing.T) {
	r, n, peers := routingFixture(t)
	broken := &incompleteTables{fakeNetwork: n, listError: errors.New("interrupted dump")}
	r.network = broken
	n.routes = n.routes[:1]
	if err := r.ReconcileRemoteNodes(t.Context(), nil); !errors.Is(err, broken.listError) {
		t.Fatalf("expected FDB dump error, got %v", err)
	}
	if len(r.program.(*fakeProgram).peers) != 0 {
		t.Fatal("interrupted netlink dump prevented peer revocation")
	}
	if len(n.calls) != 0 || r.CheckLocal() == nil {
		t.Fatal("accepted or programmed a partial initial snapshot")
	}
	broken.listError = nil
	if err := r.ReconcileRemoteNodes(t.Context(), peers); err == nil || r.CheckAttachment() == nil {
		t.Fatal("accepted missing route after acknowledged write")
	}
	if err := r.ReconcileRemoteNodes(t.Context(), peers[:1]); err == nil || r.CheckAttachment() == nil {
		t.Fatal("accepted stale FDB entry after acknowledged delete")
	}
	r.network = n
	n.calls = nil
	if err := r.ReconcileRemoteNodes(t.Context(), peers[:1]); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(n.calls, []string{"delete-fdb"}) || r.CheckLocal() != nil {
		t.Fatalf("retry should remove only the remaining stale FDB, got %v", n.calls)
	}
}
