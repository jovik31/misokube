package ebpfmanager

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"strings"

	"github/misokube/internal/podnetwork"
)

// AddLocalPod installs the MIsoKube datapath for one local Pod.
//
// The TC program is attached before the Pod is published in tc_podIDs. If the
// map update fails, the program attachment is rolled back.
func (m *Manager) AddLocalPod(ctx context.Context, pod podnetwork.LocalPod) error {
	return m.addLocalPod(ctx, pod, false)
}

func (m *Manager) addLocalPod(ctx context.Context, pod podnetwork.LocalPod, recovering bool) error {
	pod.IP = pod.IP.Unmap()
	if err := validateLocalPod(pod); err != nil {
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

	if remote, ok := m.remote[pod.IP]; ok {
		return fmt.Errorf(
			"%w: IP %s is already owned by remote pod UID %q tenant %q",
			ErrLocalPodConflict,
			pod.IP,
			remote.PodUID,
			remote.TenantID,
		)
	}

	state, exists := m.local[pod.IP]
	if exists {
		if !sameLocalPod(state.pod, pod) {
			return fmt.Errorf("%w: IP %s is already owned by pod UID %q on %q",
				ErrLocalPodConflict, pod.IP, state.pod.PodUID, state.pod.HostVethName)
		}
	} else {
		program, err := m.deps.attachPodProgram(pod.HostVethName, pod.TenantID)
		if err != nil {
			return fmt.Errorf("attach local Pod program ip=%s if=%q tenant=%q: %w",
				pod.IP, pod.HostVethName, pod.TenantID, err)
		}
		state = localPodState{
			pod: localPodRecord{
				PodUID:          pod.PodUID,
				TenantID:        pod.TenantID,
				HostVethName:    pod.HostVethName,
				HostVethIfIndex: pod.HostVethIfIndex,
			},
			program: program,
		}
	}

	// Refreshing an existing endpoint also repairs a lost map entry.
	if err := m.deps.upsertEndpoint(pod.IP, pod.TenantID, pod.HostVethIfIndex); err != nil {
		err = classifyEndpointError(err)
		if recovering && errors.Is(err, ErrEndpointCapacity) {
			// This veth already exists. Keep its source check attached and
			// reserve the owner, so neither remote updates nor a restart
			// retry can take its address. DEL still owns teardown.
			state.pendingEndpoint = true
			m.local[pod.IP] = state
			return fmt.Errorf("%w: %w", podnetwork.ErrLocalEndpointPending, err)
		}
		if exists {
			return fmt.Errorf("refresh local Pod endpoint %s: %w", pod.IP, err)
		}
		rollbackErr := state.program.Close()
		return errors.Join(
			fmt.Errorf("publish local Pod endpoint %s: %w", pod.IP, err),
			wrapRollbackError("detach local Pod program", rollbackErr),
		)
	}
	state.pendingEndpoint = false
	m.local[pod.IP] = state
	return nil
}

// DeleteLocalPod removes one local Pod from the MIsoKube datapath.
//
// The shared endpoint-map entry is removed before the TC program is detached,
// so new traffic cannot be redirected to an endpoint while it is being torn
// down. A missing in-memory record is valid after a daemon restart: deleting
// the map entry is still useful and the veth deletion performed by podnetwork
// removes any TC filters that remain attached to that interface.
//
// If the same IP is currently tracked as remote, this method refuses to touch
// the shared map entry. This protects a newly reused remote IP from a late CNI
// DEL for an older local Pod.
func (m *Manager) DeleteLocalPod(ctx context.Context, ip netip.Addr) error {
	ip = ip.Unmap()
	if err := validateLocalPodIP(ip); err != nil {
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

	if remote, ok := m.remote[ip]; ok {
		return fmt.Errorf(
			"%w: IP %s is currently owned by remote pod UID %q tenant %q",
			ErrLocalPodConflict,
			ip,
			remote.PodUID,
			remote.TenantID,
		)
	}

	state, tracked := m.local[ip]

	if err := m.deps.deleteEndpoint(ip); err != nil {
		return fmt.Errorf("delete local Pod endpoint %s: %w", ip, err)
	}

	if !tracked {
		return nil
	}

	closeErr := state.program.Close()

	// Once the endpoint map entry is gone, this manager no longer considers
	// the Pod reachable. Remove the in-memory record even if detaching the TC
	// program reports an error. podnetwork will still delete the veth, which
	// removes any filter left on that interface, and a later CNI DEL can then
	// complete idempotently instead of being stuck on a one-shot Close error.
	delete(m.local, ip)

	if closeErr != nil {
		return fmt.Errorf("detach local Pod program %s: %w", ip, closeErr)
	}

	return nil
}

func validateLocalPod(pod podnetwork.LocalPod) error {
	if err := validateLocalPodIP(pod.IP); err != nil {
		return err
	}
	if strings.TrimSpace(pod.PodUID) == "" {
		return fmt.Errorf("%w: pod UID is empty", ErrInvalidLocalPod)
	}
	if strings.TrimSpace(pod.TenantID) == "" {
		return fmt.Errorf("%w: tenant ID is empty", ErrInvalidLocalPod)
	}
	if strings.TrimSpace(pod.HostVethName) == "" {
		return fmt.Errorf("%w: host veth name is empty", ErrInvalidLocalPod)
	}
	if pod.HostVethIfIndex <= 0 {
		return fmt.Errorf(
			"%w: invalid host veth ifindex %d",
			ErrInvalidLocalPod,
			pod.HostVethIfIndex,
		)
	}
	return nil
}

func validateLocalPodIP(ip netip.Addr) error {
	if !ip.IsValid() || !ip.Is4() || ip.Zone() != "" {
		return fmt.Errorf("%w: invalid IPv4 Pod address %s", ErrInvalidLocalPod, ip)
	}
	return nil
}

func sameLocalPod(record localPodRecord, pod podnetwork.LocalPod) bool {
	return record.PodUID == pod.PodUID &&
		record.TenantID == pod.TenantID &&
		record.HostVethName == pod.HostVethName &&
		record.HostVethIfIndex == pod.HostVethIfIndex
}

func wrapRollbackError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}
