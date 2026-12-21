package k8s

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	namespaceTenantLabel = "misokube.com/tenant"
	namespaceManaged     = "misokube.com/managed"
	vclusterAnnotation   = "misokube.com/vcluster"
	podSecurityEnforce   = "pod-security.kubernetes.io/enforce"
)

// CheckNamespace requires the platform operator's registration before provisioning.
func CheckNamespace(ctx context.Context, client kubernetes.Interface, name, tenant string) error {
	namespace, err := client.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return fmt.Errorf("namespace %q must be registered by a platform operator", name)
	}
	if err != nil {
		return err
	}
	if namespace.DeletionTimestamp != nil {
		return fmt.Errorf("namespace %q is terminating", name)
	}
	if namespace.Labels[namespaceManaged] != "true" || namespace.Labels[namespaceTenantLabel] != tenant || namespace.Annotations[vclusterAnnotation] != tenant {
		return fmt.Errorf("namespace %q must register tenant %q", name, tenant)
	}
	if level := namespace.Labels[podSecurityEnforce]; level != "baseline" && level != "restricted" {
		return fmt.Errorf("namespace %q requires Baseline or Restricted Pod Security", name)
	}
	return nil
}
