package ebpfmanager

import (
	"context"
	"fmt"
	"net/netip"
	"sort"

	"github/misokube/pkg/ebpf"
)

// ReconcileRemotePods makes the remote portion of tc_podIDs match desired.
//
// This method is intended for daemon startup and full reconciliations. It
// enumerates the real shared BPF map so stale remote entries left by a crashed
// daemon can be removed even when Manager.remote starts empty.
//
// Local entries are never swept. A desired remote Pod that collides with an
// actual local BPF endpoint is rejected, even if local userspace recovery has
// not populated Manager.local yet.
func (m *Manager) ReconcileRemotePods(
	ctx context.Context,
	desired []RemotePod,
) error {
	desiredByIP, err := normalizeDesiredRemotePods(desired)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return err
	}
	if m.deps.listEndpoints == nil {
		return fmt.Errorf("ebpfmanager: list endpoint dependency is nil")
	}

	actual, err := m.deps.listEndpoints()
	if err != nil {
		return fmt.Errorf("list Pod endpoints for remote reconciliation: %w", err)
	}

	actualByIP := make(map[netip.Addr]ebpf.PodEndpoint, len(actual))
	for _, endpoint := range actual {
		ip := endpoint.IP.Unmap()
		actualByIP[ip] = endpoint
	}

	desiredIPs := sortedRemotePodIPs(desiredByIP)

	// Validate every desired endpoint before changing the map.
	for _, ip := range desiredIPs {
		pod := desiredByIP[ip]

		if local, ok := m.local[ip]; ok {
			return fmt.Errorf(
				"%w: IP %s is already owned by local pod UID %q on %q",
				ErrRemotePodConflict,
				ip,
				local.pod.PodUID,
				local.pod.HostVethName,
			)
		}

		if endpoint, ok := actualByIP[ip]; ok &&
			endpoint.IfIndex != ebpf.RemotePodIfIndex {
			return fmt.Errorf(
				"%w: IP %s is an existing local BPF endpoint with ifindex %d",
				ErrRemotePodConflict,
				pod.IP,
				endpoint.IfIndex,
			)
		}
	}

	// Reclaim only obsolete remote slots from the complete snapshot before
	// inserting replacements. A full table otherwise cannot make progress,
	// even across restarts. Never delete on the strength of userspace alone.
	localCount := 0
	var stale []netip.Addr
	for ip, endpoint := range actualByIP {
		if endpoint.IfIndex != ebpf.RemotePodIfIndex {
			localCount++
			delete(m.remote, ip)
			continue
		}
		if _, keep := desiredByIP[ip]; !keep {
			if _, local := m.local[ip]; local {
				return fmt.Errorf("%w: local owner and remote endpoint disagree for %s", ErrRemotePodConflict, ip)
			}
			stale = append(stale, ip)
		}
	}
	// A crash can leave a local veth and durable IPAM ownership without
	// a map entry. Include those reservations in the capacity check.
	var pending []netip.Addr
	for ip, state := range m.local {
		if !state.pendingEndpoint {
			continue
		}
		if endpoint, exists := actualByIP[ip]; !exists {
			localCount++
		} else if endpoint.IfIndex != state.pod.HostVethIfIndex || endpoint.TenantID != state.pod.TenantID {
			return fmt.Errorf("%w: pending local owner conflicts with endpoint %s", ErrLocalPodConflict, ip)
		}
		pending = append(pending, ip)
	}
	for ip := range m.remote {
		if _, exists := actualByIP[ip]; !exists {
			delete(m.remote, ip)
		}
	}
	sort.Slice(stale, func(i, j int) bool { return stale[i].Less(stale[j]) })
	for _, ip := range stale {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := m.deps.deleteEndpoint(ip); err != nil {
			return fmt.Errorf("delete stale remote Pod endpoint %s: %w", ip, err)
		}
		delete(m.remote, ip)
	}
	if localCount+len(desiredIPs) > ebpf.PodEndpointCapacity {
		return fmt.Errorf("%w: %d local + %d remote exceed %d slots", ErrEndpointCapacity, localCount, len(desiredIPs), ebpf.PodEndpointCapacity)
	}

	// DEL uses the same lock, so it either canceled this reservation or
	// will remove the newly published entry. No pending owner may survive
	// a successful full sync and the resulting readiness transition.
	for _, ip := range pending {
		if err := ctx.Err(); err != nil {
			return err
		}
		state := m.local[ip]
		if err := m.deps.upsertEndpoint(ip, state.pod.TenantID, state.pod.HostVethIfIndex); err != nil {
			return fmt.Errorf("recover pending local endpoint %s: %w", ip, classifyEndpointError(err))
		}
		state.pendingEndpoint = false
		m.local[ip] = state
	}

	for _, ip := range desiredIPs {
		if err := ctx.Err(); err != nil {
			return err
		}
		pod := desiredByIP[ip]

		if err := m.deps.upsertEndpoint(
			ip,
			pod.TenantID,
			ebpf.RemotePodIfIndex,
		); err != nil {
			return fmt.Errorf(
				"publish desired remote Pod ip=%s uid=%q tenant=%q: %w",
				ip,
				pod.PodUID,
				pod.TenantID,
				classifyEndpointError(err),
			)
		}

		m.remote[ip] = remotePodRecord{
			PodUID:   pod.PodUID,
			TenantID: pod.TenantID,
		}
	}

	return nil
}

func normalizeDesiredRemotePods(
	pods []RemotePod,
) (map[netip.Addr]RemotePod, error) {
	out := make(map[netip.Addr]RemotePod, len(pods))

	for _, pod := range pods {
		pod.IP = pod.IP.Unmap()

		if err := validateRemotePod(pod); err != nil {
			return nil, err
		}

		if existing, ok := out[pod.IP]; ok {
			if existing.PodUID == pod.PodUID &&
				existing.TenantID == pod.TenantID {
				continue
			}

			return nil, fmt.Errorf(
				"%w: desired remote IP %s belongs to both UID %q tenant %q and UID %q tenant %q",
				ErrRemotePodConflict,
				pod.IP,
				existing.PodUID,
				existing.TenantID,
				pod.PodUID,
				pod.TenantID,
			)
		}

		out[pod.IP] = pod
	}

	return out, nil
}

func sortedRemotePodIPs(
	pods map[netip.Addr]RemotePod,
) []netip.Addr {
	out := make([]netip.Addr, 0, len(pods))
	for ip := range pods {
		out = append(out, ip)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Less(out[j])
	})
	return out
}
