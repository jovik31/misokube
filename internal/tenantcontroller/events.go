package tenantcontroller

import (
	"reflect"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	"github/misokube/pkg/tenantmeta"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/tools/cache"
)

func (c *Controller) registerEventHandlers() {
	c.tenantInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.onTenantAdd,
		UpdateFunc: c.onTenantUpdate,
		DeleteFunc: c.onTenantDelete,
	})

	c.nodeInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    c.onNodeAdd,
		UpdateFunc: c.onNodeUpdate,
		DeleteFunc: c.onNodeDelete,
	})
}

func (c *Controller) onTenantAdd(obj any) {
	c.enqueueTenant(obj)
}

func (c *Controller) onTenantUpdate(oldObj, newObj any) {
	oldTenant, oldOK := tenantFromObject(oldObj)
	newTenant, newOK := tenantFromObject(newObj)
	if !oldOK || !newOK {
		return
	}

	if oldTenant.UID != newTenant.UID || oldTenant.Generation != newTenant.Generation ||
		!reflect.DeepEqual(oldTenant.DeletionTimestamp, newTenant.DeletionTimestamp) ||
		!reflect.DeepEqual(oldTenant.Finalizers, newTenant.Finalizers) {
		c.enqueueTenant(newTenant)
	}
}

func (c *Controller) onTenantDelete(obj any) {
	c.enqueueTenant(obj)
}

// A new Node may satisfy an existing Tenant that was previously short of its
// requested zone count, so every Tenant must be reconsidered.
func (c *Controller) onNodeAdd(_ any) {
	c.enqueueAllTenants()
}

func (c *Controller) onNodeUpdate(oldObj, newObj any) {
	oldNode, oldOK := nodeFromObject(oldObj)
	newNode, newOK := nodeFromObject(newObj)
	if !oldOK || !newOK {
		return
	}

	// Tenant assignment is derived from Node state. Reconcile whenever the
	// fields that can affect assignment change:
	//   - schedulability
	//   - Ready state
	//   - MisoKube VTEP readiness, blocking taints and tenant labels
	if nodeAssignmentStateChanged(oldNode, newNode) {
		c.enqueueAllTenants()
	}
}

// Removing a Node can make an existing Tenant under-assigned, so all Tenants
// must be reconsidered.
func (c *Controller) onNodeDelete(_ any) {
	c.enqueueAllTenants()
}

func (c *Controller) enqueueTenant(obj any) {
	tenant, ok := tenantFromObject(obj)
	if !ok {
		return
	}

	// Tenant is cluster-scoped, therefore the queue key is simply its name.
	if tenant.Name == "" {
		return
	}

	c.queue.Add(tenant.Name)
}

func (c *Controller) enqueueAllTenants() {
	tenants, err := c.tenantLister.List(labels.Everything())
	if err != nil {
		c.logger.Error(err, "list tenants for enqueue")
		return
	}

	for _, tenant := range tenants {
		if tenant == nil || tenant.Name == "" {
			continue
		}
		c.queue.Add(tenant.Name)
	}
}

func tenantFromObject(obj any) (*misokubev1.Tenant, bool) {
	switch value := obj.(type) {
	case *misokubev1.Tenant:
		return value, value != nil

	case cache.DeletedFinalStateUnknown:
		tenant, ok := value.Obj.(*misokubev1.Tenant)
		return tenant, ok && tenant != nil

	default:
		return nil, false
	}
}

func nodeFromObject(obj any) (*corev1.Node, bool) {
	switch value := obj.(type) {
	case *corev1.Node:
		return value, value != nil

	case cache.DeletedFinalStateUnknown:
		node, ok := value.Obj.(*corev1.Node)
		return node, ok && node != nil

	default:
		return nil, false
	}
}

func nodeAssignmentStateChanged(oldNode, newNode *corev1.Node) bool {
	if oldNode.UID != newNode.UID || oldNode.Spec.Unschedulable != newNode.Spec.Unschedulable {
		return true
	}

	if nodeReady(oldNode) != nodeReady(newNode) {
		return true
	}
	if oldNode.Labels[tenantmeta.NodeVTEPReadyLabel] != newNode.Labels[tenantmeta.NodeVTEPReadyLabel] ||
		oldNode.Labels[tenantmeta.NodePolicyReadyLabel] != newNode.Labels[tenantmeta.NodePolicyReadyLabel] ||
		(oldNode.DeletionTimestamp == nil) != (newNode.DeletionTimestamp == nil) ||
		hasBlockingTaint(oldNode) != hasBlockingTaint(newNode) {
		return true
	}

	return !reflect.DeepEqual(
		tenantmeta.Tenants(oldNode.Labels),
		tenantmeta.Tenants(newNode.Labels),
	)
}
