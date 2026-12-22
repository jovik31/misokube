package noderouting

import (
	"bytes"
	"context"
	"fmt"

	"github/misokube/pkg/network"
)

// Unseen entries and drifted entries both need a set operation. Keeping
// them distinct lets us catch ambiguous dumps before issuing any writes.
type entryState uint8

const (
	missing entryState = iota
	drifted
	matched
)

type peerState struct {
	route, neighbor, fdb entryState
}

type tableChanges struct {
	state          []peerState
	staleRoutes    []network.Route
	staleNeighbors []network.Neighbor
	staleFDB       []network.FDBEntry
}

func (d tableChanges) empty() bool {
	if len(d.staleRoutes)+len(d.staleNeighbors)+len(d.staleFDB) != 0 {
		return false
	}
	for _, s := range d.state {
		if s.route != matched || s.neighbor != matched || s.fdb != matched {
			return false
		}
	}
	return true
}

// compare checks complete netlink snapshots even when the informer state
// has not changed. Drift under an existing key requires a replacement,
// never a stale delete against the entry we just repaired.
func (p peerPlan) compare(n networkOps, ifIndex, vni int) (tableChanges, error) {
	d := tableChanges{state: make([]peerState, len(p.nodes))}
	routes, err := n.ListRoutes(ifIndex)
	if err != nil {
		return d, fmt.Errorf("noderouting: list VXLAN routes: %w", err)
	}
	for _, r := range routes {
		if r.IfIndex != ifIndex {
			return d, fmt.Errorf("noderouting: unexpected route interface %d", r.IfIndex)
		}
		i, wanted := p.byPrefix[r.Prefix]
		if !wanted {
			// Leave unrelated directly connected routes alone.
			if r.Gateway.IsValid() {
				d.staleRoutes = append(d.staleRoutes, r)
			}
			continue
		}
		if d.state[i].route != missing {
			return d, fmt.Errorf("noderouting: duplicate route for %s", r.Prefix)
		}
		d.state[i].route = drifted
		if r == routeFor(ifIndex, p.nodes[i]) {
			d.state[i].route = matched
		}
	}

	neighbors, err := n.ListNeighbors(ifIndex)
	if err != nil {
		return d, fmt.Errorf("noderouting: list VXLAN neighbors: %w", err)
	}
	for _, v := range neighbors {
		if v.IfIndex != ifIndex {
			return d, fmt.Errorf("noderouting: unexpected neighbor interface %d", v.IfIndex)
		}
		i, wanted := p.byVTEP[v.IP]
		if !wanted {
			d.staleNeighbors = append(d.staleNeighbors, v)
			continue
		}
		if d.state[i].neighbor != missing {
			return d, fmt.Errorf("noderouting: duplicate neighbor for %s", v.IP)
		}
		d.state[i].neighbor = drifted
		if !v.Dynamic && bytes.Equal(v.MAC, p.nodes[i].VTEPMAC) {
			d.state[i].neighbor = matched
		}
	}

	fdb, err := n.ListFDB(ifIndex)
	if err != nil {
		return d, fmt.Errorf("noderouting: list VXLAN FDB: %w", err)
	}
	for _, f := range fdb {
		if f.IfIndex != ifIndex || len(f.MAC) != 6 {
			return d, fmt.Errorf("noderouting: invalid FDB entry on interface %d for %s", f.IfIndex, f.MAC)
		}
		i, wanted := p.byMAC[[6]byte(f.MAC)]
		if !wanted {
			d.staleFDB = append(d.staleFDB, f)
			continue
		}
		if d.state[i].fdb != missing {
			return d, fmt.Errorf("noderouting: duplicate FDB entry for %s", f.MAC)
		}
		d.state[i].fdb = drifted
		if !f.Dynamic && f.RemoteIP == p.nodes[i].UnderlayIP && (f.VNI == 0 || f.VNI == vni) {
			d.state[i].fdb = matched
		}
	}
	return d, nil
}

func (d tableChanges) apply(ctx context.Context, n networkOps, ifIndex int, nodes []RemoteNode) error {
	for i, node := range nodes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if d.state[i].fdb != matched {
			if err := n.SetFDB(fdbFor(ifIndex, node)); err != nil {
				return fmt.Errorf("noderouting: set FDB for Node %s: %w", node.Name, err)
			}
		}
		if d.state[i].neighbor != matched {
			if err := n.SetNeighbor(neighborFor(ifIndex, node)); err != nil {
				return fmt.Errorf("noderouting: set neighbor for Node %s: %w", node.Name, err)
			}
		}
		if d.state[i].route != matched {
			if err := n.ReplaceRoute(routeFor(ifIndex, node)); err != nil {
				return fmt.Errorf("noderouting: set route for Node %s: %w", node.Name, err)
			}
		}
	}
	for _, route := range d.staleRoutes {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := n.DeleteRoute(route); err != nil {
			return fmt.Errorf("noderouting: delete stale route %s: %w", route.Prefix, err)
		}
	}
	for _, neighbor := range d.staleNeighbors {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := n.DeleteNeighbor(neighbor); err != nil {
			return fmt.Errorf("noderouting: delete stale neighbor %s: %w", neighbor.IP, err)
		}
	}
	for _, fdb := range d.staleFDB {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := n.DeleteFDB(fdb); err != nil {
			return fmt.Errorf("noderouting: delete stale FDB entry for %s: %w", fdb.RemoteIP, err)
		}
	}
	return nil
}
