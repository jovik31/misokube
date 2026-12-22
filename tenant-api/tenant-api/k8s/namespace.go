package k8s

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

const (
	namespaceTenantLabel = "misokube.com/tenant"
	namespaceManaged     = "misokube.com/managed"
	vclusterAnnotation   = "misokube.com/vcluster"
	podSecurityEnforce   = "pod-security.kubernetes.io/enforce"
)

// registeredNamespace requires the platform operator's registration before provisioning.
func registeredNamespace(ctx context.Context, client kubernetes.Interface, name, tenant string) (types.UID, error) {
	namespace, err := client.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", fmt.Errorf("namespace %q must be registered by a platform operator", name)
	}
	if err != nil {
		return "", err
	}
	if namespace.DeletionTimestamp != nil || namespace.Status.Phase == corev1.NamespaceTerminating {
		return "", fmt.Errorf("namespace %q is terminating", name)
	}
	if namespace.Labels[namespaceManaged] != "true" || namespace.Labels[namespaceTenantLabel] != tenant || namespace.Annotations[vclusterAnnotation] != tenant {
		return "", fmt.Errorf("namespace %q must register tenant %q", name, tenant)
	}
	if level := namespace.Labels[podSecurityEnforce]; level != "baseline" && level != "restricted" {
		return "", fmt.Errorf("namespace %q requires Baseline or Restricted Pod Security", name)
	}
	if namespace.UID == "" {
		return "", fmt.Errorf("namespace %q has no UID", name)
	}
	return namespace.UID, nil
}
