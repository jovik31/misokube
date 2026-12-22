package nodewatcher

import (
	"slices"

	"github/misokube/pkg/tenantmeta"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/cache"
)

// Only fields consumed by reconcileAll and remoteNodeFor affect routing.
// Tenant placement, heartbeat and condition updates have separate watchers.
func routingChanged(previous, next any) bool {
	a, ok := previous.(*corev1.Node)
	b, valid := next.(*corev1.Node)
	if !ok || !valid || a == nil || b == nil {
		return true
	}
	return a.UID != b.UID || a.Name != b.Name ||
		(a.DeletionTimestamp == nil) != (b.DeletionTimestamp == nil) ||
		a.Spec.PodCIDR != b.Spec.PodCIDR || !slices.Equal(a.Spec.PodCIDRs, b.Spec.PodCIDRs) ||
		!slices.Equal(a.Status.Addresses, b.Status.Addresses) ||
		a.Labels[tenantmeta.NodeVTEPReadyLabel] != b.Labels[tenantmeta.NodeVTEPReadyLabel] ||
		a.Annotations[tenantmeta.NodeVTEPIPAnnotation] != b.Annotations[tenantmeta.NodeVTEPIPAnnotation] ||
		a.Annotations[tenantmeta.NodeVTEPMACAnnotation] != b.Annotations[tenantmeta.NodeVTEPMACAnnotation]
}

func (w *Watcher) registerEventHandlers() {
	w.nodeInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) {
			w.queue.Add(fullSyncKey)
		},
		UpdateFunc: func(old, next any) {
			if routingChanged(old, next) {
				w.queue.Add(fullSyncKey)
			}
		},
		DeleteFunc: func(any) {
			w.queue.Add(fullSyncKey)
		},
	})
}
