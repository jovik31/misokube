package tenantcontroller

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sort"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
)

const assignedCondition = "Assigned"

func (c *Controller) updateTenantStatus(
	ctx context.Context,
	tenant *misokubev1.Tenant,
	assignment assignmentResult,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := c.misokube.
			MIsoKubeV1().
			Tenants().
			Get(ctx, tenant.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("get current tenant %s: %w", tenant.Name, err)
		}

		// UpdateStatus carries this read's UID and resourceVersion. Recheck
		// the original work item on every conflict, including recreation at
		// the same generation. The informer enqueues the new state.
		if current.UID != tenant.UID || current.Generation != tenant.Generation ||
			current.DeletionTimestamp != nil || !slices.Contains(current.Finalizers, tenantFinalizer) {
			return nil
		}

		mod := current.DeepCopy()
		mod.Status.AssignedNodes = assignedNodeNames(assignment.nodes)

		status := metav1.ConditionFalse
		message := fmt.Sprintf(
			"tenant is assigned to %d of %d requested nodes",
			len(assignment.nodes),
			current.Spec.Zones,
		)

		if assignment.ready {
			status = metav1.ConditionTrue
			message = fmt.Sprintf(
				"tenant is assigned to %d nodes",
				len(assignment.nodes),
			)
		}

		apimeta.SetStatusCondition(&mod.Status.Conditions, metav1.Condition{
			Type:               assignedCondition,
			Status:             status,
			ObservedGeneration: current.Generation,
			Reason:             assignment.reason,
			Message:            message,
		})

		if reflect.DeepEqual(current.Status, mod.Status) {
			return nil
		}

		if _, err := c.misokube.
			MIsoKubeV1().
			Tenants().
			UpdateStatus(ctx, mod, metav1.UpdateOptions{}); err != nil {
			return err
		}

		return nil
	})
}

func assignedNodeNames(nodes []*corev1.Node) []string {
	names := make([]string, 0, len(nodes))

	for _, node := range nodes {
		if node == nil {
			continue
		}
		names = append(names, node.Name)
	}

	sort.Strings(names)
	return names
}
