package k8s

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

var tenantGVR = schema.GroupVersionResource{Group: "misokube.com", Version: "v1", Resource: "tenants"}

var ErrProvisioningChanged = errors.New("provisioning target changed")

// Provisioning pins a single request to the operator's registration and
// the exact Tenant revision acknowledged by the API server. A later request
// must establish its own identity, even when both names are reused.
type Provisioning struct {
	client                  kubernetes.Interface
	tenants                 dynamic.ResourceInterface
	name, namespace         string
	namespaceUID, tenantUID types.UID
	generation, zones       int64
}

func NewProvisioning(ctx context.Context, client kubernetes.Interface, dyn dynamic.Interface, name string) (*Provisioning, error) {
	p := &Provisioning{client: client, tenants: dyn.Resource(tenantGVR), name: name, namespace: "misokube-" + name}
	uid, err := registeredNamespace(ctx, client, p.namespace, name)
	if err != nil {
		return nil, err
	}
	p.namespaceUID = uid
	return p, nil
}

func (p *Provisioning) checkRegistration(ctx context.Context) error {
	uid, err := registeredNamespace(ctx, p.client, p.namespace, p.name)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrProvisioningChanged, err)
	}
	if uid != p.namespaceUID {
		return fmt.Errorf("%w: Namespace %q was replaced", ErrProvisioningChanged, p.namespace)
	}
	return nil
}

// EnsureTenant reads back the server-assigned UID and generation from the
// write response, never from a later lookup by name.
func (p *Provisioning) EnsureTenant(ctx context.Context, zones int) error {
	if zones < 1 || p.tenantUID != "" {
		return fmt.Errorf("invalid provisioning request")
	}
	current, err := p.tenants.Get(ctx, p.name, metav1.GetOptions{})
	create := apierrors.IsNotFound(err)
	if err != nil && !create {
		return err
	}
	if err = p.checkRegistration(ctx); err != nil {
		return err
	}
	var previous types.UID
	if create {
		current, err = p.tenants.Create(ctx, &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "misokube.com/v1", "kind": "Tenant", "metadata": map[string]any{"name": p.name}, "spec": map[string]any{"zones": int64(zones)},
		}}, metav1.CreateOptions{})
	} else {
		previous = current.GetUID()
		if previous == "" || current.GetDeletionTimestamp() != nil {
			return fmt.Errorf("%w: Tenant %q is unavailable", ErrProvisioningChanged, p.name)
		}
		old, found, readErr := unstructured.NestedInt64(current.Object, "spec", "zones")
		if readErr != nil {
			return fmt.Errorf("read Tenant zones: %w", readErr)
		}
		if !found || old != int64(zones) {
			if err := unstructured.SetNestedField(current.Object, int64(zones), "spec", "zones"); err != nil {
				return err
			}
			current, err = p.tenants.Update(ctx, current, metav1.UpdateOptions{})
		}
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) || apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: %w", ErrProvisioningChanged, err)
	}
	if err != nil {
		return err
	}
	if previous != "" && current.GetUID() != previous {
		return ErrProvisioningChanged
	}
	p.tenantUID, p.generation, p.zones = current.GetUID(), current.GetGeneration(), int64(zones)
	return p.match(current)
}

func (p *Provisioning) match(t *unstructured.Unstructured) error {
	zones, found, err := unstructured.NestedInt64(t.Object, "spec", "zones")
	if err != nil || !found || p.generation <= 0 || p.tenantUID == "" || t.GetName() != p.name ||
		t.GetDeletionTimestamp() != nil || t.GetUID() != p.tenantUID || t.GetGeneration() != p.generation || zones != p.zones {
		return fmt.Errorf("%w: Tenant %q is no longer the requested revision", ErrProvisioningChanged, p.name)
	}
	return nil
}

func (p *Provisioning) assigned(ctx context.Context) (bool, error) {
	if err := p.checkRegistration(ctx); err != nil {
		return false, err
	}
	t, err := p.tenants.Get(ctx, p.name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, ErrProvisioningChanged
	}
	if err != nil {
		return false, err
	}
	if err := p.match(t); err != nil {
		return false, err
	}
	return tenantAssigned(t), nil
}

func (p *Provisioning) WaitTenantAssigned(ctx context.Context, timeout time.Duration) error {
	return wait.PollUntilContextTimeout(ctx, 2*time.Second, timeout, true, p.assigned)
}

// Verify is a fresh check at a side-effect boundary. A change after assignment
// stops this request instead of silently adopting a newer target.
func (p *Provisioning) Verify(ctx context.Context) error {
	ok, err := p.assigned(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: Tenant %q lost its assignment", ErrProvisioningChanged, p.name)
	}
	return ctx.Err()
}

func tenantAssigned(tenant *unstructured.Unstructured) bool {
	if tenant == nil || tenant.GetGeneration() <= 0 || tenant.GetDeletionTimestamp() != nil {
		return false
	}
	conditions, found, err := unstructured.NestedSlice(tenant.Object, "status", "conditions")
	if err != nil || !found {
		return false
	}
	assigned := false
	for _, item := range conditions {
		condition, ok := item.(map[string]any)
		if !ok || condition["type"] != "Assigned" {
			continue
		}
		observed, ok := condition["observedGeneration"].(int64)
		if assigned || condition["status"] != "True" || !ok || observed != tenant.GetGeneration() {
			return false
		}
		assigned = true
	}
	return assigned
}
