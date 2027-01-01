package nodewatcher

import (
	"context"
	"fmt"
	"time"

	"github/misokube/internal/noderouting"
	"github/misokube/pkg/tenantmeta"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
)

func (w *Watcher) reconcileAll(ctx context.Context) error {
	started := time.Now()
	w.localWork.Store(&started)
	defer w.localWork.Store(nil)
	current := w.health.Load()
	node, err := w.nodeLister.Get(w.localNodeName)
	if err != nil {
		return fmt.Errorf("get local Node: %w", err)
	}
	cidr, err := nodeIPv4PodCIDR(node)
	if err != nil || cidr != w.localPodCIDR || node.UID != w.localNodeUID || node.DeletionTimestamp != nil {
		return fmt.Errorf("local Node identity or PodCIDR changed")
	}
	underlay, err := NodeInternalIPv4(node)
	if err != nil {
		return err
	}
	var local noderouting.LocalNode
	if current != nil {
		// Record loss before attempting a repair, even on the same ifindex.
		if time.Since(current.checked) >= maxCheckAge {
			return errStaleRouting
		}
		if err := w.routing.CheckLocal(); err != nil {
			return err
		}
		local = current.local
		if local.UnderlayIP != underlay {
			return fmt.Errorf("local Node underlay IP changed")
		}
	} else {
		local, err = w.routing.EnsureLocal(w.localPodCIDR, underlay)
		if err != nil {
			return fmt.Errorf("ensure local VTEP: %w", err)
		}
	}
	nodes, err := w.nodeLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list Nodes: %w", err)
	}

	desired := make([]noderouting.RemoteNode, 0, len(nodes))
	for _, node := range nodes {
		if node == nil || node.Name == w.localNodeName {
			continue
		}

		remote, ready, err := remoteNodeFor(node)
		if err != nil {
			return err
		}
		if !ready {
			continue
		}
		desired = append(desired, remote)
	}

	if err := w.routing.ReconcileRemoteNodes(ctx, desired); err != nil {
		return err
	}
	if err := w.routing.CheckLocal(); err != nil {
		return err
	}
	// Stop timing local work before the Node API call.
	w.localWork.Store(nil)
	if err := w.publishLocalVTEP(ctx, node, local); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if current == nil {
		w.generation++
		w.logger.Info("verified node routing", "ifindex", local.IfIndex, "vtepMAC", local.VTEPMAC, "epoch", w.generation)
	}
	next := &routingHealth{epoch: w.generation, local: local, checked: started}
	if !w.health.CompareAndSwap(current, next) {
		return fmt.Errorf("routing invalidated during reconciliation")
	}
	return nil
}

func remoteNodeFor(node *corev1.Node) (noderouting.RemoteNode, bool, error) {
	if node == nil {
		return noderouting.RemoteNode{}, false, nil
	}

	vtep, ready, err := tenantmeta.VTEPFromMetadata(node.Labels, node.Annotations)
	if err != nil {
		return noderouting.RemoteNode{}, false, fmt.Errorf("node %s VTEP metadata: %w", node.Name, err)
	}
	if !ready {
		return noderouting.RemoteNode{}, false, nil
	}

	podCIDR, err := nodeIPv4PodCIDR(node)
	if err != nil {
		return noderouting.RemoteNode{}, false, err
	}
	underlayIP, err := NodeInternalIPv4(node)
	if err != nil {
		return noderouting.RemoteNode{}, false, err
	}

	return noderouting.RemoteNode{
		Name:       node.Name,
		PodCIDR:    podCIDR,
		UnderlayIP: underlayIP,
		VTEPIP:     vtep.IP,
		VTEPMAC:    vtep.MAC,
	}, true, nil
}
