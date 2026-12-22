package ebpfmanager

import (
	"context"
	"fmt"

	"github/misokube/internal/podnetwork"
)

// RecoverLocalPod reinstalls the eBPF datapath for a local Pod discovered
// during daemon startup.
//
// Recovery deliberately uses the same installation path as a normal ADD.
// pkg/ebpf attaches TC programs with filter replacement, so stale MIsoKube TC
// filters left by the previous daemon process are atomically replaced by the
// new program instance. If the pinned map is full, keep the TC program
// and owner until a full remote sweep can reclaim obsolete slots.
//
// The caller is responsible for rediscovering HostVethName and HostVethIfIndex
// from Linux state before calling this method.
func (m *Manager) RecoverLocalPod(
	ctx context.Context,
	pod podnetwork.LocalPod,
) error {
	if err := m.addLocalPod(ctx, pod, true); err != nil {
		return fmt.Errorf(
			"recover local Pod %s: %w",
			pod.IP,
			err,
		)
	}

	return nil
}
