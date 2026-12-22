package podnetwork

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"sync"

	"github/misokube/internal/nodeipam"
	"github/misokube/pkg/network"
)

var (
	ErrInvalidDependency = errors.New("podnetwork: invalid dependency")
	ErrInvalidConfig     = errors.New("podnetwork: invalid config")
	ErrInvalidRequest    = errors.New("podnetwork: invalid request")
	ErrAllocationMissing = errors.New("podnetwork: allocation not found")

	// podLinkGateway is a synthetic next-hop visible only inside each Pod
	// network namespace. The host veth does not own this address.
	podLinkGateway = netip.MustParseAddr("169.254.1.1")
)

// nodeIPAM is the part of NodeIPAM used by the pod network configurator.
type nodeIPAM interface {
	Allocate(context.Context, nodeipam.Request) (nodeipam.Allocation, error)
	Release(context.Context, nodeipam.Owner) error
	Retire(context.Context, nodeipam.Owner) error
	Get(nodeipam.Owner) (nodeipam.Allocation, bool)
	List() []nodeipam.Allocation
}

// networkOps is the Linux network API used by the configurator.
// pkg/network keeps netlink and network namespace types behind this boundary.
type networkOps interface {
	SetupVeth(
		netnsPath string,
		ifName string,
		podIP netip.Addr,
		gateway netip.Addr,
		mtu int,
	) (network.Veth, error)
	DeleteVeth(netnsPath, ifName string) error
	RemovePodVeth(network.Veth) error
	CheckVeth(netnsPath, ifName string, podIP netip.Addr) error
	FindPodVeth(podIP netip.Addr) (network.Veth, error)
	InspectPodVeth(podIP netip.Addr) (network.Veth, error)
	PurgePodConnections(podIP netip.Addr) error
	DisablePodVeth(network.Veth) error
}

// Revoke disables an existing attachment while keeping its address reserved
// for CNI DEL. The current allocation must still match the API snapshot.
func (c *Configurator) Revoke(ctx context.Context, expected nodeipam.Allocation) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	current, ok := c.ipam.Get(expected.Owner)
	if !ok || current != expected {
		return nil
	}
	if _, revoked := c.revoked[expected.Owner]; revoked {
		return nil
	}
	veth, err := c.network.FindPodVeth(current.IP)
	if err == nil {
		err = c.network.DisablePodVeth(veth)
	}
	if err != nil && !errors.Is(err, network.ErrPodVethNotFound) {
		return fmt.Errorf("disable Pod veth for %s: %w", current.IP, err)
	}
	if err := c.datapath.DeleteLocalPod(ctx, current.IP); err != nil {
		return err
	}
	c.revoked[expected.Owner] = struct{}{}
	return nil
}

// localDatapath is the local pod datapath API required by the configurator.
type localDatapath interface {
	AddLocalPod(context.Context, LocalPod) error
	DeleteLocalPod(context.Context, netip.Addr) error
	RecoverLocalPod(context.Context, LocalPod) error
}

// Configurator creates and removes the network state for local pods.
type Configurator struct {
	mu       sync.Mutex
	revoked  map[nodeipam.Owner]struct{}
	ipam     nodeIPAM
	network  networkOps
	datapath localDatapath

	podGateway netip.Addr
	mtu        int
}

// New creates a local pod network configurator.
func New(
	ipam nodeIPAM,
	network networkOps,
	datapath localDatapath,
	mtu int,
) (*Configurator, error) {
	if ipam == nil {
		return nil, fmt.Errorf("%w: node IPAM is nil", ErrInvalidDependency)
	}
	if network == nil {
		return nil, fmt.Errorf("%w: network operations are nil", ErrInvalidDependency)
	}
	if datapath == nil {
		return nil, fmt.Errorf("%w: datapath is nil", ErrInvalidDependency)
	}
	if mtu <= 0 {
		return nil, fmt.Errorf("%w: invalid MTU %d", ErrInvalidConfig, mtu)
	}

	return &Configurator{
		revoked:    make(map[nodeipam.Owner]struct{}),
		ipam:       ipam,
		network:    network,
		datapath:   datapath,
		podGateway: podLinkGateway,
		mtu:        mtu,
	}, nil
}

// AddPod allocates an address, configures the pod veth pair, and installs the
// local datapath state. On failure, it rolls back completed steps.
func (c *Configurator) AddPod(ctx context.Context, req Request) (Result, error) {
	if err := validateAddRequest(req); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	owner := ownerFromRequest(req)
	if _, revoked := c.revoked[owner]; revoked {
		return Result{}, fmt.Errorf("pod attachment has been revoked")
	}
	if existing, ok := c.ipam.Get(owner); ok {
		return Result{}, fmt.Errorf("pod attachment already holds IP %s", existing.IP)
	}
	allocation, err := c.ipam.Allocate(ctx, nodeipam.Request{
		Owner:    owner,
		PodUID:   req.PodUID,
		TenantID: req.TenantID,
	})
	if err != nil {
		return Result{}, fmt.Errorf("allocate pod IP: %w", err)
	}

	veth, err := c.network.SetupVeth(
		req.NetNS,
		req.IfName,
		allocation.IP,
		c.podGateway,
		c.mtu,
	)
	if err != nil {
		setupErr := fmt.Errorf("setup pod network: %w", err)
		if errors.Is(err, network.ErrVethCleanupIncomplete) {
			return Result{}, setupErr
		}
		return Result{}, errors.Join(setupErr, wrapError("rollback pod IP", c.ipam.Release(ctx, owner)))
	}

	pod := LocalPod{
		IP:              allocation.IP,
		PodUID:          allocation.PodUID,
		TenantID:        allocation.TenantID,
		HostVethName:    veth.HostName,
		HostVethIfIndex: veth.HostIfIndex,
	}

	if err := c.datapath.AddLocalPod(ctx, pod); err != nil {
		datapathErr := fmt.Errorf("configure local datapath: %w", err)
		if err := c.network.RemovePodVeth(veth); err != nil {
			return Result{}, errors.Join(datapathErr, fmt.Errorf("rollback pod network: %w", err))
		}
		return Result{}, errors.Join(datapathErr, wrapError("rollback pod IP", c.ipam.Release(ctx, owner)))
	}

	return Result{
		IP:              allocation.IP,
		Gateway:         c.podGateway,
		HostVethName:    veth.HostName,
		HostVethIfIndex: veth.HostIfIndex,
	}, nil
}

// DelPod removes the link before clearing datapath state and retiring the IP.
// NetNS may be empty because CNI DEL can run after the pod namespace is gone.
func (c *Configurator) DelPod(ctx context.Context, req Request) error {
	if err := validateOwnerRequest(req); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	owner := ownerFromRequest(req)
	allocation, ok := c.ipam.Get(owner)
	if !ok {
		return nil
	}
	return c.removeAttachment(ctx, allocation, req.NetNS, cniDEL)
}

// Allocations returns a snapshot for comparison after live owner checks.
func (c *Configurator) Allocations() []nodeipam.Allocation {
	return c.ipam.List()
}

// RetireOrphan uses the DEL path only if the entire observed allocation is
// unchanged. A runtime GC omission alone cannot explain a surviving link.
func (c *Configurator) RetireOrphan(ctx context.Context, expected nodeipam.Allocation, sandboxGone bool) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	current, ok := c.ipam.Get(expected.Owner)
	if !ok {
		return nil
	}
	if current != expected {
		return fmt.Errorf("network attachment changed during recovery")
	}
	source := runtimeGC
	if sandboxGone {
		source = operatorRecovery
	}
	return c.removeAttachment(ctx, current, "", source)
}

type cleanupSource int

const (
	cniDEL cleanupSource = iota
	runtimeGC
	operatorRecovery
)

// The caller holds c.mu through cleanup and the durable retirement.
func (c *Configurator) removeAttachment(ctx context.Context, allocation nodeipam.Allocation, netns string, source cleanupSource) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	owner := allocation.Owner

	// Use the host link when it survives sandbox teardown. Fall back to the
	// sandbox interface for partially configured attachments without a host route.
	lookup := c.network.InspectPodVeth
	if source == cniDEL {
		lookup = c.network.FindPodVeth
	}
	veth, err := lookup(allocation.IP)
	switch {
	case err == nil:
		if source == runtimeGC {
			return fmt.Errorf("quarantined %s: surviving Pod veth requires sandbox verification", allocation.IP)
		}
		err = c.network.RemovePodVeth(veth)
	case errors.Is(err, network.ErrPodVethNotFound):
		if source == cniDEL {
			err = c.network.DeleteVeth(netns, owner.IfName)
		} else {
			// InspectPodVeth has also ruled out ambiguous managed links.
			// Recovery has no namespace handle for a sandbox-side fallback.
			err = nil
		}
	}
	if err != nil {
		return fmt.Errorf("remove Pod veth for %s: %w", allocation.IP, err)
	}
	if err := c.datapath.DeleteLocalPod(ctx, allocation.IP); err != nil {
		return fmt.Errorf("delete local datapath: %w", err)
	}

	if err := c.network.PurgePodConnections(allocation.IP); err != nil {
		return fmt.Errorf("remove Pod connection state: %w", err)
	}
	if err := c.ipam.Retire(ctx, owner); err != nil {
		return fmt.Errorf("retire pod IP %s: %w", allocation.IP, err)
	}
	delete(c.revoked, owner)

	return nil
}

// CheckPod verifies that the allocation exists and that the pod interface has
// the expected IP address.
func (c *Configurator) CheckPod(ctx context.Context, req Request) error {
	if err := validateCheckRequest(req); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	allocation, ok := c.ipam.Get(ownerFromRequest(req))
	if !ok {
		return ErrAllocationMissing
	}

	if err := c.network.CheckVeth(req.NetNS, req.IfName, allocation.IP); err != nil {
		return fmt.Errorf("check pod network: %w", err)
	}

	return nil
}

func ownerFromRequest(req Request) nodeipam.Owner {
	return nodeipam.Owner{
		ContainerID: req.ContainerID,
		IfName:      req.IfName,
	}
}

func validateOwnerRequest(req Request) error {
	if req.ContainerID == "" {
		return fmt.Errorf("%w: container ID is empty", ErrInvalidRequest)
	}
	if req.IfName == "" {
		return fmt.Errorf("%w: interface name is empty", ErrInvalidRequest)
	}
	return nil
}

func validateAddRequest(req Request) error {
	if err := validateOwnerRequest(req); err != nil {
		return err
	}
	if req.NetNS == "" {
		return fmt.Errorf("%w: network namespace is empty", ErrInvalidRequest)
	}
	if req.PodUID == "" {
		return fmt.Errorf("%w: pod UID is empty", ErrInvalidRequest)
	}
	if req.TenantID == "" {
		return fmt.Errorf("%w: tenant ID is empty", ErrInvalidRequest)
	}
	return nil
}

func validateCheckRequest(req Request) error {
	if err := validateOwnerRequest(req); err != nil {
		return err
	}
	if req.NetNS == "" {
		return fmt.Errorf("%w: network namespace is empty", ErrInvalidRequest)
	}
	return nil
}

func wrapError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}
