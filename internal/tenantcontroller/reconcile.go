package tenantcontroller

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	"github/misokube/pkg/tenantmeta"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
)

func (c *Controller) reconcileKey(ctx context.Context, key string) error {
	tenant, err := c.tenantLister.Get(key)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("get tenant %s: %w", key, err)
	}

	if tenant.DeletionTimestamp != nil {
		return c.reconcileDelete(ctx, tenant)
	}

	// Names are immutable. Wait for deletion of legacy invalid records
	// without acquiring a cleanup obligation or retrying indefinitely.
	labelKey, err := tenantmeta.NodeTenantLabel(tenant.Name)
	if err != nil {
		c.logger.Error(err, "cannot assign tenant", "tenant", tenant.Name)
		return nil
	}

	if !slices.Contains(tenant.Finalizers, tenantFinalizer) {
		if err := c.ensureFinalizer(ctx, tenant); err != nil {
			return err
		}
	}

	// Node writes and status updates each verify the live Tenant against
	// this snapshot, including after a successful finalizer patch.
	assignment, err := c.reconcileAssignments(ctx, tenant, labelKey)
	if err != nil {
		return err
	}

	if err := c.updateTenantStatus(ctx, tenant, assignment); err != nil {
		return err
	}

	if assignment.reason == "ScaleDownBlocked" {
		c.queue.AddAfter(tenant.Name, blockedRetryDelay)
	} else if assignment.reason == "InsufficientNodes" {
		c.queue.AddAfter(tenant.Name, 3*blockedRetryDelay)
	}

	return nil
}

func (c *Controller) reconcileDelete(ctx context.Context, tenant *misokubev1.Tenant) error {
	if !slices.Contains(tenant.Finalizers, tenantFinalizer) {
		return nil
	}

	// Legacy names may even be too long for a Namespace label value.
	// In that case no such binding can exist and the selector itself
	// would be rejected by the API server.
	if len(validation.IsValidLabelValue(tenant.Name)) == 0 {
		bound, err := c.kube.CoreV1().Namespaces().List(ctx, metav1.ListOptions{
			LabelSelector: labels.Set{tenantmeta.NamespaceTenantLabel: tenant.Name}.String(),
		})
		if err != nil {
			return fmt.Errorf("list Namespaces bound to tenant %s: %w", tenant.Name, err)
		}
		if len(bound.Items) != 0 {
			c.logger.Info("tenant deletion waits for bound Namespaces",
				"tenant", tenant.Name, "namespaces", len(bound.Items))
			c.queue.AddAfter(tenant.Name, blockedRetryDelay)
			return nil
		}
	}

	activeNodes, err := c.pods.ActiveTenantPodNodes(ctx, tenant.Name)
	if err != nil {
		return fmt.Errorf("list active pods for tenant %s: %w", tenant.Name, err)
	}
	if len(activeNodes) != 0 {
		c.logger.Info("tenant deletion waits for active pods", "tenant", tenant.Name, "nodes", len(activeNodes))
		c.queue.AddAfter(tenant.Name, blockedRetryDelay)
		return nil
	}

	// A legacy name that cannot fit the Node label could never have been
	// assigned. Release only our finalizer, after both dependent checks.
	labelKey, err := tenantmeta.NodeTenantLabel(tenant.Name)
	if err != nil {
		return c.removeFinalizer(ctx, tenant)
	}

	// Deletion is uncommon and must be authoritative. Query the API directly
	// instead of depending on the Node informer cache before removing the
	// finalizer.
	nodes, err := c.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: labels.Set{labelKey: "true"}.String(),
	})
	if err != nil {
		return fmt.Errorf("list nodes for tenant %s cleanup: %w", tenant.Name, err)
	}
	for i := range nodes.Items {
		if err := c.patchNodeTenantLabel(ctx, tenant, &nodes.Items[i], labelKey, false); err != nil {
			return err
		}
	}

	return c.removeFinalizer(ctx, tenant)
}

func (c *Controller) ensureFinalizer(ctx context.Context, tenant *misokubev1.Tenant) error {
	if _, err := tenantmeta.NodeTenantLabel(tenant.Name); err != nil {
		return err
	}
	return c.setFinalizer(ctx, tenant, true)
}

func (c *Controller) removeFinalizer(ctx context.Context, tenant *misokubev1.Tenant) error {
	return c.setFinalizer(ctx, tenant, false)
}

func (c *Controller) setFinalizer(ctx context.Context, tenant *misokubev1.Tenant, present bool) error {
	client := c.misokube.MIsoKubeV1().Tenants()
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current, err := client.Get(ctx, tenant.Name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if current.UID != tenant.UID {
			return fmt.Errorf("tenant %s was replaced", tenant.Name)
		}
		if slices.Contains(current.Finalizers, tenantFinalizer) == present {
			return nil
		}
		if present && current.DeletionTimestamp != nil {
			return fmt.Errorf("tenant %s is already deleting", tenant.Name)
		}
		if !present && current.DeletionTimestamp == nil {
			return fmt.Errorf("tenant %s is still active", tenant.Name)
		}

		// JSON merge patch replaces this entire array. Rebuild it on every
		// conflict so a concurrent controller's changes survive either edit.
		finalizers := current.Finalizers
		if present {
			finalizers = append(finalizers, tenantFinalizer)
		} else {
			finalizers = slices.DeleteFunc(finalizers, func(f string) bool { return f == tenantFinalizer })
		}
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{
			"uid": current.UID, "resourceVersion": current.ResourceVersion, "finalizers": finalizers,
		}})
		if err != nil {
			return err
		}
		_, err = client.Patch(ctx, tenant.Name, types.MergePatchType, patch, metav1.PatchOptions{})
		return err
	})
	if err != nil {
		return fmt.Errorf("update tenant %s finalizer: %w", tenant.Name, err)
	}
	return nil
}
