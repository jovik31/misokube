package tenantcontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	"github/misokube/pkg/tenantmeta"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

type assignmentResult struct {
	nodes  []*corev1.Node
	reason string
	ready  bool
}

func (c *Controller) reconcileAssignments(
	ctx context.Context,
	tenant *misokubev1.Tenant,
	labelKey string,
) (assignmentResult, error) {
	nodes, err := c.nodeLister.List(labels.Everything())
	if err != nil {
		return assignmentResult{}, fmt.Errorf(
			"list nodes: %w",
			err,
		)
	}

	assigned := assignedNodes(nodes, tenant.Name)
	desired := max(tenant.Spec.Zones, 0)

	if len(assigned) < desired {
		need := desired - len(assigned)

		candidates := scaleUpCandidates(
			nodes,
			tenant.Name,
		)

		candidates, err = c.rankScaleUpCandidates(
			ctx,
			candidates,
		)
		if err != nil {
			return assignmentResult{}, err
		}

		if need > len(candidates) {
			need = len(candidates)
		}

		for _, node := range candidates[:need] {
			if err := c.patchNodeTenantLabel(ctx, tenant, node, labelKey, true); err != nil {
				return assignmentResult{}, err
			}

			c.logger.Info(
				"assigned tenant to node",
				"tenant",
				tenant.Name,
				"node",
				node.Name,
			)

			assigned = append(
				assigned,
				node,
			)
		}
	}

	if len(assigned) > desired {
		activePodNodes, err :=
			c.pods.ActiveTenantPodNodes(
				ctx,
				tenant.Name,
			)
		if err != nil {
			return assignmentResult{}, err
		}

		removeCount :=
			len(assigned) - desired

		removable := scaleDownCandidates(
			assigned,
			activePodNodes,
		)

		if removeCount > len(removable) {
			removeCount = len(removable)
		}

		remove := make(
			map[string]struct{},
			removeCount,
		)

		for _, node := range removable[:removeCount] {
			if err := c.patchNodeTenantLabel(ctx, tenant, node, labelKey, false); err != nil {
				return assignmentResult{}, err
			}

			c.logger.Info(
				"removed tenant from node",
				"tenant",
				tenant.Name,
				"node",
				node.Name,
			)

			remove[node.Name] = struct{}{}
		}

		if len(remove) != 0 {
			remaining := make(
				[]*corev1.Node,
				0,
				len(assigned)-len(remove),
			)

			for _, node := range assigned {
				if _, removed :=
					remove[node.Name]; removed {
					continue
				}

				remaining = append(
					remaining,
					node,
				)
			}

			assigned = remaining
		}
	}

	sort.Slice(
		assigned,
		func(i, j int) bool {
			return assigned[i].Name <
				assigned[j].Name
		},
	)

	switch {
	case len(assigned) < desired:
		return assignmentResult{
			nodes:  assigned,
			reason: "InsufficientNodes",
			ready:  false,
		}, nil

	case len(assigned) > desired:
		return assignmentResult{
			nodes:  assigned,
			reason: "ScaleDownBlocked",
			ready:  false,
		}, nil

	default:
		return assignmentResult{
			nodes:  assigned,
			reason: "Assigned",
			ready:  true,
		}, nil
	}
}

func assignedNodes(
	nodes []*corev1.Node,
	tenant string,
) []*corev1.Node {
	out := make([]*corev1.Node, 0)

	for _, node := range nodes {
		if tenantmeta.HasTenant(
			node.Labels,
			tenant,
		) {
			out = append(
				out,
				node,
			)
		}
	}

	return out
}

func scaleUpCandidates(
	nodes []*corev1.Node,
	tenant string,
) []*corev1.Node {
	out := make([]*corev1.Node, 0)

	for _, node := range nodes {
		if tenantmeta.HasTenant(
			node.Labels,
			tenant,
		) {
			continue
		}

		if !nodeEligible(node) {
			continue
		}

		out = append(
			out,
			node,
		)
	}

	sort.Slice(
		out,
		func(i, j int) bool {
			left :=
				tenantmeta.TenantCount(
					out[i].Labels,
				)

			right :=
				tenantmeta.TenantCount(
					out[j].Labels,
				)

			if left != right {
				return left < right
			}

			return out[i].Name <
				out[j].Name
		},
	)

	return out
}

func scaleDownCandidates(
	nodes []*corev1.Node,
	activePodNodes map[string]struct{},
) []*corev1.Node {
	out := make(
		[]*corev1.Node,
		0,
		len(nodes),
	)

	for _, node := range nodes {
		if _, hasPods :=
			activePodNodes[node.Name]; hasPods {
			continue
		}

		out = append(
			out,
			node,
		)
	}

	// Remove nodes with the most tenants first.
	// Use the node name to keep the result stable.
	sort.Slice(
		out,
		func(i, j int) bool {
			left :=
				tenantmeta.TenantCount(
					out[i].Labels,
				)

			right :=
				tenantmeta.TenantCount(
					out[j].Labels,
				)

			if left != right {
				return left > right
			}

			return out[i].Name >
				out[j].Name
		},
	)

	return out
}

func (c *Controller) patchNodeTenantLabel(
	ctx context.Context,
	tenant *misokubev1.Tenant,
	node *corev1.Node,
	labelKey string,
	present bool,
) error {
	nodes := c.kube.CoreV1().Nodes()
	current, err := nodes.Get(ctx, node.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get node %s: %w", node.Name, err)
	}
	if nodeAssignmentStateChanged(node, current) {
		return fmt.Errorf("node %s changed during tenant assignment", node.Name)
	}

	// A Node patch cannot atomically test a second resource. Check the
	// Tenant closest to the write, including during deletion cleanup.
	live, err := c.misokube.MIsoKubeV1().Tenants().Get(ctx, tenant.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get tenant %s before Node patch: %w", tenant.Name, err)
	}
	if live.UID != tenant.UID || live.Generation != tenant.Generation ||
		!slices.Contains(live.Finalizers, tenantFinalizer) ||
		(live.DeletionTimestamp == nil) != (tenant.DeletionTimestamp == nil) ||
		(present && live.DeletionTimestamp != nil) {
		return fmt.Errorf("tenant %s changed during Node assignment", tenant.Name)
	}

	var value any
	if present {
		value = "true"
	}
	patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
		"uid": current.UID, "resourceVersion": current.ResourceVersion,
		"labels": map[string]any{labelKey: value},
	}})
	if err != nil {
		return fmt.Errorf("marshal node label patch: %w", err)
	}
	// On conflict requeue the whole decision. A new Node snapshot could
	// change ranking, eligibility or the safety of a scale-down.
	if _, err := nodes.Patch(ctx, node.Name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return fmt.Errorf("patch tenant label on node %s: %w", node.Name, err)
	}
	return nil
}

func nodeEligible(
	node *corev1.Node,
) bool {
	if node == nil {
		return false
	}

	if node.Spec.Unschedulable {
		return false
	}

	if !nodeReady(node) {
		return false
	}

	if node.DeletionTimestamp != nil || node.Labels[tenantmeta.NodeVTEPReadyLabel] != "true" ||
		node.Labels[tenantmeta.NodePolicyReadyLabel] != "true" {
		return false
	}

	if hasBlockingTaint(node) {
		return false
	}

	return true
}

func hasBlockingTaint(
	node *corev1.Node,
) bool {
	if node == nil {
		return false
	}

	for _, taint := range node.Spec.Taints {
		switch taint.Effect {
		case corev1.TaintEffectNoSchedule,
			corev1.TaintEffectNoExecute:
			return true
		}
	}

	return false
}

func nodeReady(
	node *corev1.Node,
) bool {
	if node == nil {
		return false
	}

	for _, condition := range node.Status.Conditions {
		if condition.Type !=
			corev1.NodeReady {
			continue
		}

		return condition.Status ==
			corev1.ConditionTrue
	}

	return false
}
