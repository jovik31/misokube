package noderouting

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github/misokube/pkg/ebpf"
	"github/misokube/pkg/ebpf/loader"
	"github/misokube/pkg/network"
)

// RemoteNode contains the transport information required to reach one remote
// Node. Tenant membership deliberately does not participate in node routing.
type RemoteNode struct {
	Name       string
	PodCIDR    netip.Prefix
	UnderlayIP netip.Addr
	VTEPIP     netip.Addr
	VTEPMAC    net.HardwareAddr
}

type networkOps interface {
	EnsureVXLAN(network.VXLANConfig) (network.VXLANLink, error)
	CheckVXLAN(network.VXLANConfig, network.VXLANLink) error

	ReplaceRoute(network.Route) error
	DeleteRoute(network.Route) error
	ListRoutes(int) ([]network.Route, error)

	SetNeighbor(network.Neighbor) error
	DeleteNeighbor(network.Neighbor) error
	ListNeighbors(int) ([]network.Neighbor, error)

	SetFDB(network.FDBEntry) error
	DeleteFDB(network.FDBEntry) error
	ListFDB(int) ([]network.FDBEntry, error)
}

type nodeProgram interface {
	Close() error
	Release() error
	CheckAttachment(int) error
	CheckPeerVTEPs(map[netip.Addr][6]byte) error
	ReplacePeerVTEPs(map[netip.Addr][6]byte) error
}

type nodeProgramAttacher func(string) (nodeProgram, error)

// Routing owns the node-wide VXLAN transport and its node-level eBPF program.
// Kubernetes-specific watching and metadata publication live in nodewatcher.
type Routing struct {
	mu sync.Mutex

	network networkOps
	config  Config

	attachNodeProgram nodeProgramAttacher
	setVXLANIfIndex   func(int) error
	checkVXLANIfIndex func(int) error
	program           nodeProgram
	local             *LocalNode
	link              network.VXLANLink
	vxlan             network.VXLANConfig
	peers             map[netip.Addr][6]byte
}

// New creates node routing with one shared node-wide VXLAN interface.
func New(networkOps networkOps, config Config) (*Routing, error) {
	if networkOps == nil {
		return nil, fmt.Errorf("noderouting: network operations are nil")
	}
	if strings.TrimSpace(config.InterfaceName) == "" {
		return nil, fmt.Errorf("noderouting: VXLAN interface name is empty")
	}
	if config.VNI <= 0 || config.VNI > 1<<24-1 {
		return nil, fmt.Errorf("noderouting: invalid VNI %d", config.VNI)
	}
	if config.Port <= 0 || config.Port > 65535 {
		return nil, fmt.Errorf("noderouting: invalid VXLAN port %d", config.Port)
	}
	if config.MTU <= 0 {
		return nil, fmt.Errorf("noderouting: invalid MTU %d", config.MTU)
	}

	attach := ebpf.AttachNodeProgram
	if config.ServiceReplies {
		attach = ebpf.AttachServiceNodeProgram
	}
	return &Routing{
		network: networkOps,
		config:  config,
		attachNodeProgram: func(ifName string) (nodeProgram, error) {
			return attach(ifName)
		},
		setVXLANIfIndex:   ebpf.SetVXLANIfIndex,
		checkVXLANIfIndex: loader.CheckVXLANIfIndex,
	}, nil
}

// WatchLocal reports link events independently of the Kubernetes Node watch.
func (r *Routing) WatchLocal(ctx context.Context, notify func()) error {
	return network.WatchLink(ctx, r.config.InterfaceName, notify)
}

// CheckLocal requires the original device, TC program, redirect target and
// peer identities from a successful full reconciliation.
func (r *Routing) CheckLocal() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkAttachmentLocked(); err != nil {
		return err
	}
	if r.config.ServiceReplies {
		return r.program.CheckPeerVTEPs(r.peers)
	}
	return nil
}

// CheckAttachment verifies the local kernel path without walking the peer
// identity map. CheckLocal performs that audit during full reconciliation.
func (r *Routing) CheckAttachment() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.checkAttachmentLocked()
}

func (r *Routing) checkAttachmentLocked() error {
	if r.local == nil || r.program == nil || r.peers == nil {
		return errors.New("node routing has not been reconciled")
	}
	if err := r.network.CheckVXLAN(r.vxlan, r.link); err != nil {
		return err
	}
	if err := r.checkVXLANIfIndex(r.local.IfIndex); err != nil {
		return err
	}
	return r.program.CheckAttachment(r.local.IfIndex)
}

// EnsureLocal creates/reuses the local VXLAN VTEP, binds it to the Node
// InternalIP used as the underlay source, publishes its ifindex for Pod TC
// programs, and attaches the node eBPF program. It is safe to call again with
// the same PodCIDR and underlay address.
func (r *Routing) EnsureLocal(podCIDR netip.Prefix, underlayIP netip.Addr) (LocalNode, error) {
	if r == nil {
		return LocalNode{}, fmt.Errorf("noderouting: routing is nil")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ensureLocalLocked(podCIDR, underlayIP)
}

// ReconcileRemoteNodes makes the dedicated VXLAN interface match the complete
// desired remote-node set.
//
// Programming order is FDB -> neighbor -> route, so a route is exposed only
// after its L2/VXLAN resolution exists. Stale cleanup happens in the reverse
// direction. The sweep uses actual kernel state, so a fresh daemon removes
// entries left behind by a previous crashed process.
func (r *Routing) ReconcileRemoteNodes(ctx context.Context, desired []RemoteNode) error {
	if r == nil {
		return fmt.Errorf("noderouting: routing is nil")
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.local == nil || r.program == nil {
		return fmt.Errorf("noderouting: local VTEP is not initialized")
	}
	r.peers = nil
	if err := ctx.Err(); err != nil {
		return err
	}

	target, err := planPeers(desired)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Revoke departed peers even when the kernel cannot return a complete
	// forwarding table. TC consults this map independently of readiness.
	var peers map[netip.Addr][6]byte
	if r.config.ServiceReplies {
		peers = make(map[netip.Addr][6]byte, len(target.nodes))
		for _, node := range target.nodes {
			peers[node.VTEPIP] = [6]byte(node.VTEPMAC)
		}
		if err := r.program.ReplacePeerVTEPs(peers); err != nil {
			return fmt.Errorf("noderouting: reconcile peer VTEPs: %w", err)
		}
	} else {
		// A non-nil peer set is also the completion marker for CheckLocal.
		peers = make(map[netip.Addr][6]byte)
	}
	changes, err := target.compare(r.network, r.local.IfIndex, r.config.VNI)
	if err != nil {
		return err
	}
	if !changes.empty() {
		if err := changes.apply(ctx, r.network, r.local.IfIndex, target.nodes); err != nil {
			return err
		}
		// Netlink acknowledgement alone does not establish convergence.
		// Check the complete result before restoring local readiness.
		remaining, err := target.compare(r.network, r.local.IfIndex, r.config.VNI)
		if err != nil {
			return err
		}
		if !remaining.empty() {
			return errors.New("noderouting: VXLAN tables still differ after reconciliation")
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	r.peers = peers
	return nil
}

// Close explicitly detaches the node eBPF program. The daemon does not call
// this on ordinary shutdown so an already-established node datapath survives a
// process restart; this method exists for tests and explicit teardown.
func (r *Routing) Close() error {
	if r == nil {
		return nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.program == nil {
		return nil
	}
	err := r.program.Close()
	r.program = nil
	return err
}

// The per-interface kernel keys are the Pod prefix, VTEP address and
// Ethernet address. Reject contradictory requests before touching any map.
type peerPlan struct {
	nodes    []RemoteNode
	byPrefix map[netip.Prefix]int
	byVTEP   map[netip.Addr]int
	byMAC    map[[6]byte]int
}

func planPeers(nodes []RemoteNode) (peerPlan, error) {
	out := make([]RemoteNode, len(nodes))
	for i, node := range nodes {
		normalized, err := normalizeRemoteNode(node)
		if err != nil {
			return peerPlan{}, err
		}
		out[i] = normalized
	}
	slices.SortFunc(out, func(a, b RemoteNode) int { return strings.Compare(a.Name, b.Name) })
	plan := peerPlan{
		nodes:    out[:0],
		byPrefix: make(map[netip.Prefix]int, len(out)),
		byVTEP:   make(map[netip.Addr]int, len(out)),
		byMAC:    make(map[[6]byte]int, len(out)),
	}
	for _, node := range out {
		i := len(plan.nodes)
		if i != 0 && plan.nodes[i-1].Name == node.Name {
			if !remoteNodeEqual(plan.nodes[i-1], node) {
				return peerPlan{}, fmt.Errorf("noderouting: conflicting desired state for Node %s", node.Name)
			}
			continue
		}
		if old, found := plan.byVTEP[node.VTEPIP]; found {
			return peerPlan{}, fmt.Errorf("noderouting: Nodes %s and %s both own VTEP %s", plan.nodes[old].Name, node.Name, node.VTEPIP)
		}
		mac := [6]byte(node.VTEPMAC)
		if old, found := plan.byMAC[mac]; found {
			return peerPlan{}, fmt.Errorf("noderouting: Nodes %s and %s both own MAC %s", plan.nodes[old].Name, node.Name, node.VTEPMAC)
		}
		// Every prefix has a canonical VTEP. Equal prefixes would have
		// collided on their address above.
		plan.byPrefix[node.PodCIDR] = i
		plan.byVTEP[node.VTEPIP] = i
		plan.byMAC[mac] = i
		plan.nodes = append(plan.nodes, node)
	}
	return plan, nil
}

func normalizeRemoteNode(node RemoteNode) (RemoteNode, error) {
	node.Name = strings.TrimSpace(node.Name)
	if node.Name == "" {
		return RemoteNode{}, fmt.Errorf("noderouting: remote Node name is empty")
	}

	node.PodCIDR = node.PodCIDR.Masked()
	expectedVTEP, err := VTEPAddress(node.PodCIDR)
	if err != nil {
		return RemoteNode{}, fmt.Errorf("noderouting: Node %s: %w", node.Name, err)
	}

	node.UnderlayIP = node.UnderlayIP.Unmap()
	if !node.UnderlayIP.IsValid() || !node.UnderlayIP.Is4() || node.UnderlayIP.Zone() != "" || node.UnderlayIP.IsUnspecified() {
		return RemoteNode{}, fmt.Errorf("noderouting: Node %s has invalid IPv4 underlay IP %s", node.Name, node.UnderlayIP)
	}

	node.VTEPIP = node.VTEPIP.Unmap()
	if !node.VTEPIP.IsValid() || !node.VTEPIP.Is4() || node.VTEPIP.Zone() != "" {
		return RemoteNode{}, fmt.Errorf("noderouting: Node %s has invalid IPv4 VTEP IP %s", node.Name, node.VTEPIP)
	}
	if node.VTEPIP != expectedVTEP.Addr() {
		return RemoteNode{}, fmt.Errorf(
			"noderouting: Node %s VTEP IP %s does not match first PodCIDR address %s",
			node.Name,
			node.VTEPIP,
			expectedVTEP.Addr(),
		)
	}

	if len(node.VTEPMAC) != 6 {
		return RemoteNode{}, fmt.Errorf("noderouting: Node %s has invalid VTEP MAC %q", node.Name, node.VTEPMAC)
	}
	// Borrow the MAC for this reconciliation. The persisted peer map holds
	// six-byte values and netlink copies addresses on actual writes.
	return node, nil
}

func remoteNodeEqual(a, b RemoteNode) bool {
	return a.Name == b.Name &&
		a.PodCIDR == b.PodCIDR &&
		a.UnderlayIP == b.UnderlayIP &&
		a.VTEPIP == b.VTEPIP &&
		bytes.Equal(a.VTEPMAC, b.VTEPMAC)
}
