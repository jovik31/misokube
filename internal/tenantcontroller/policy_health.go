package tenantcontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github/misokube/internal/policyhealth"
	"github/misokube/pkg/tenantmeta"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/cache"
)

// RunPolicyHealth runs only on the leader. A stopped writer produces no
// event at expiry, so sweep even when there are no Node or Lease changes.
func (c *Controller) RunPolicyHealth(ctx context.Context, namespace string) {
	if !cache.WaitForCacheSync(ctx.Done(), c.nodeInformer.HasSynced) {
		return
	}
	wait.UntilWithContext(ctx, func(ctx context.Context) {
		if err := c.reconcilePolicyHealth(ctx, namespace); err != nil && ctx.Err() == nil {
			c.logger.Error(err, "reconcile worker policy readiness")
		}
	}, 2*time.Second)
}

func (c *Controller) reconcilePolicyHealth(ctx context.Context, namespace string) error {
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	leases, listErr := c.kube.CoordinationV1().Leases(namespace).List(listCtx, metav1.ListOptions{
		LabelSelector: policyhealth.Label + "=true",
	})
	byName := make(map[string]*coordinationv1.Lease)
	if listErr == nil {
		for i := range leases.Items {
			byName[leases.Items[i].Name] = &leases.Items[i]
		}
	}
	nodes, err := c.nodeLister.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list Nodes: %w", err)
	}
	for _, node := range nodes {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		current, present := node.Labels[tenantmeta.NodePolicyReadyLabel]
		ready := node.DeletionTimestamp == nil && node.Labels[tenantmeta.NodeVTEPReadyLabel] == "true" &&
			policyhealth.Fresh(byName[policyhealth.Name(node.UID)], node, time.Now())
			// Do not taint unrelated Nodes where MisoKube never ran.
		if !present && !participatingNode(node) {
			continue
		}
		taints := policyTaints(node.Spec.Taints, ready)
		if ((ready && current == "true") || (!ready && !present)) && slices.Equal(taints, node.Spec.Taints) {
			continue
		}
		// Avoid writing a decision across a concurrent Node update or replacement.
		var value any
		if ready {
			value = "true"
		}
		// A mutable Pod selector makes kubelet reject existing Pods at
		// reboot before the agent can renew. NoSchedule gates new bindings
		// without changing kubelet admission for already-bound Pods.
		patch, err := json.Marshal(map[string]any{"spec": map[string]any{"taints": taints}, "metadata": map[string]any{
			"resourceVersion": node.ResourceVersion, "uid": node.UID,
			"labels": map[string]any{tenantmeta.NodePolicyReadyLabel: value},
		}})
		if err != nil {
			return err
		}
		patchCtx, stop := context.WithTimeout(ctx, 5*time.Second)
		_, err = c.kube.CoreV1().Nodes().Patch(patchCtx, node.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		stop()
		if err != nil {
			c.logger.Error(err, "update worker policy readiness", "node", node.Name)
			continue
		}
		c.logger.Info("worker policy readiness changed", "node", node.Name, "ready", ready)
	}
	return listErr
}

func participatingNode(node *corev1.Node) bool {
	for k := range node.Labels {
		if k == tenantmeta.NodeVTEPReadyLabel || strings.HasPrefix(k, tenantmeta.NodeTenantLabelPrefix) {
			return true
		}
	}
	return false
}

func policyTaints(current []corev1.Taint, ready bool) []corev1.Taint {
	next := slices.DeleteFunc(slices.Clone(current), func(t corev1.Taint) bool {
		return t.Key == tenantmeta.NodePolicyTaint && t.Effect == corev1.TaintEffectNoSchedule
	})
	if !ready {
		next = append(next, corev1.Taint{Key: tenantmeta.NodePolicyTaint, Value: "true", Effect: corev1.TaintEffectNoSchedule})
	}
	return next
}
