package noderouting

import (
	"fmt"
	"maps"
	"net"
	"net/netip"
	"slices"
	"testing"

	"github/misokube/pkg/network"
)

// benchmarkNetwork models the three netlink tables with constant-time
// mutations. Costs include the Go reconciliation and copying table snapshots,
// but exclude netlink syscalls and the separate BPF peer identity map.
type benchmarkNetwork struct {
	networkOps
	routes    map[netip.Prefix]network.Route
	neighbors map[netip.Addr]network.Neighbor
	fdb       map[[6]byte]network.FDBEntry
	writes    int
	lists     int
}

func (n *benchmarkNetwork) ReplaceRoute(r network.Route) error {
	n.writes++
	n.routes[r.Prefix] = r
	return nil
}

func (n *benchmarkNetwork) DeleteRoute(r network.Route) error {
	n.writes++
	delete(n.routes, r.Prefix)
	return nil
}

func (n *benchmarkNetwork) ListRoutes(int) ([]network.Route, error) {
	n.lists++
	return slices.AppendSeq(make([]network.Route, 0, len(n.routes)), maps.Values(n.routes)), nil
}

func (n *benchmarkNetwork) SetNeighbor(v network.Neighbor) error {
	n.writes++
	n.neighbors[v.IP] = v
	return nil
}

func (n *benchmarkNetwork) DeleteNeighbor(v network.Neighbor) error {
	n.writes++
	delete(n.neighbors, v.IP)
	return nil
}

func (n *benchmarkNetwork) ListNeighbors(int) ([]network.Neighbor, error) {
	n.lists++
	return slices.AppendSeq(make([]network.Neighbor, 0, len(n.neighbors)), maps.Values(n.neighbors)), nil
}

func (n *benchmarkNetwork) SetFDB(v network.FDBEntry) error {
	n.writes++
	n.fdb[[6]byte(v.MAC)] = v
	return nil
}

func (n *benchmarkNetwork) DeleteFDB(v network.FDBEntry) error {
	n.writes++
	delete(n.fdb, [6]byte(v.MAC))
	return nil
}

func (n *benchmarkNetwork) ListFDB(int) ([]network.FDBEntry, error) {
	n.lists++
	return slices.AppendSeq(make([]network.FDBEntry, 0, len(n.fdb)), maps.Values(n.fdb)), nil
}

func BenchmarkReconcileRemoteNodes(b *testing.B) {
	for _, size := range []int{3, 32, 128, 512} {
		for _, scenario := range []string{"unchanged", "one-underlay-change"} {
			b.Run(fmt.Sprintf("%s/peers=%d", scenario, size), func(b *testing.B) {
				n := &benchmarkNetwork{
					routes:    make(map[netip.Prefix]network.Route, size),
					neighbors: make(map[netip.Addr]network.Neighbor, size),
					fdb:       make(map[[6]byte]network.FDBEntry, size),
				}
				r := &Routing{network: n, local: &LocalNode{IfIndex: 17}, program: &fakeProgram{}}
				nodes := make([]RemoteNode, size)
				for i := range nodes {
					hi, lo := byte(i>>8), byte(i)
					prefix := netip.PrefixFrom(netip.AddrFrom4([4]byte{10, hi, lo, 0}), 24)
					nodes[i] = RemoteNode{
						Name:       fmt.Sprintf("peer-%04d", i),
						PodCIDR:    prefix,
						VTEPIP:     prefix.Addr().Next(),
						VTEPMAC:    net.HardwareAddr{2, 0, 0, 0, hi, lo},
						UnderlayIP: netip.AddrFrom4([4]byte{172, 16, hi, lo}),
					}
				}
				ctx := b.Context()
				if err := r.ReconcileRemoteNodes(ctx, nodes); err != nil {
					b.Fatal(err)
				}
				other := netip.MustParseAddr("172.20.0.1")
				n.writes, n.lists = 0, 0
				b.ReportAllocs()
				for b.Loop() {
					if scenario == "one-underlay-change" {
						nodes[0].UnderlayIP, other = other, nodes[0].UnderlayIP
					}
					if err := r.ReconcileRemoteNodes(ctx, nodes); err != nil {
						b.Fatal(err)
					}
				}
				if len(n.fdb) != size || len(n.routes) != size || len(n.neighbors) != size ||
					n.fdb[[6]byte(nodes[0].VTEPMAC)].RemoteIP != nodes[0].UnderlayIP {
					b.Fatal("failed to converge")
				}
				b.ReportMetric(float64(n.writes)/float64(b.N), "writes/op")
				b.ReportMetric(float64(n.lists)/float64(b.N), "lists/op")
			})
		}
	}
}
