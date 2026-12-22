package ebpfmanager

import (
	"github/misokube/internal/servicepolicy"
	"k8s.io/apimachinery/pkg/types"
)

// LocalServicePods snapshots the local endpoints that have been installed in
// the datapath. Service policy joins these records with the current Pod UID
// and Namespace from Kubernetes.
func (m *Manager) LocalServicePods() []servicepolicy.LocalPod {
	m.mu.Lock()
	defer m.mu.Unlock()

	pods := make([]servicepolicy.LocalPod, 0, len(m.local))
	for ip, state := range m.local {
		if state.pendingEndpoint {
			continue
		}
		pods = append(pods, servicepolicy.LocalPod{
			IP:      ip,
			IfIndex: state.pod.HostVethIfIndex,
			IfName:  state.pod.HostVethName,
			UID:     types.UID(state.pod.PodUID),
		})
	}

	return pods
}
