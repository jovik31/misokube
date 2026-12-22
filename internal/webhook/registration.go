package webhook

import (
	"context"
	"errors"
	"fmt"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Only the trusted ReplicaSet controller can bootstrap a missing admission
// endpoint. The scheduler binds via pods/binding and the kubelet reports
// readiness via pods/status. Neither needs an exception for Pod UPDATE.
//
// The API server evaluates this condition even when no webhook is reachable.
// The platform Namespace must reserve Deployment and ReplicaSet writes for
// trusted operators and controllers. Pod metadata alone never proves ownership.
const requirePodAdmission = `!(
  request.namespace == 'misokube-system' &&
  request.operation == 'CREATE' &&
  request.userInfo.username in [
    'system:serviceaccount:kube-system:replicaset-controller',
    'system:kube-controller-manager'
  ] &&
  object.spec.serviceAccountName == 'orchestrator-service-account' &&
  object.spec.?hostNetwork.orValue(false) &&
  size(object.spec.containers) == 1 &&
  object.spec.containers[0].name == 'orchestrator' &&
  object.spec.containers[0].?command.orValue([]) == ['/orchestrator'] &&
  !has(object.spec.initContainers) &&
  has(object.metadata.labels) &&
  object.metadata.labels[?'app'].orValue('') == 'orchestrator' &&
  object.metadata.labels[?'pod-template-hash'].orValue('') != '' &&
  has(object.metadata.ownerReferences) && size(object.metadata.ownerReferences) == 1 &&
  object.metadata.ownerReferences.exists(o,
    o.apiVersion == 'apps/v1' && o.kind == 'ReplicaSet' &&
    o.?controller.orValue(false) && o.uid != '' &&
    o.name == 'orchestrator-' + object.metadata.labels['pod-template-hash'] &&
    object.metadata.?generateName.orValue('') == o.name + '-') &&
  ['misokube.com/tenant', 'misokube.io/tenant'].all(k,
    !(k in object.metadata.labels) &&
    (!has(object.metadata.annotations) || !(k in object.metadata.annotations)))
)`

// EnsureMutatingWebhookConfiguration creates or updates Pod admission.
func EnsureMutatingWebhookConfiguration(
	ctx context.Context,
	kubeClient kubernetes.Interface,
	namespace string,
	caBundle []byte,
) error {
	if kubeClient == nil {
		return errors.New(
			"kubernetes client is nil",
		)
	}

	if namespace == "" {
		return errors.New(
			"webhook namespace is empty",
		)
	}

	if len(caBundle) == 0 {
		return errors.New(
			"webhook CA bundle is empty",
		)
	}

	path := validateEndpoint
	port := WebhookServicePort

	failurePolicy := admissionregistrationv1.Fail
	sideEffects := admissionregistrationv1.SideEffectClassNone
	scope := admissionregistrationv1.NamespacedScope

	timeoutSeconds := int32(5)

	desired :=
		&admissionregistrationv1.MutatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{
				Name: WebhookConfigurationName,
			},
			Webhooks: []admissionregistrationv1.MutatingWebhook{
				{
					Name: "pods.misokube.com",

					ClientConfig: admissionregistrationv1.WebhookClientConfig{
						Service: &admissionregistrationv1.ServiceReference{
							Namespace: namespace,
							Name:      WebhookServiceName,
							Path:      &path,
							Port:      &port,
						},
						CABundle: caBundle,
					},

					Rules: []admissionregistrationv1.RuleWithOperations{
						{
							Operations: []admissionregistrationv1.OperationType{
								admissionregistrationv1.Create,
								admissionregistrationv1.Update,
							},
							Rule: admissionregistrationv1.Rule{
								APIGroups: []string{
									"",
								},
								APIVersions: []string{
									"v1",
								},
								Resources: []string{
									"pods",
								},
								Scope: &scope,
							},
						},
					},

					FailurePolicy:  &failurePolicy,
					SideEffects:    &sideEffects,
					TimeoutSeconds: &timeoutSeconds,

					AdmissionReviewVersions: []string{
						"v1",
					},
				},
			},
		}

	// Legacy installs in default share a Namespace with ordinary workloads.
	// Keep every request there on the original fail-closed path.
	if namespace == "misokube-system" {
		desired.Webhooks[0].MatchConditions = []admissionregistrationv1.MatchCondition{{
			Name:       "require-pod-admission",
			Expression: requirePodAdmission,
		}}
	}

	client := kubeClient.
		AdmissionregistrationV1().
		MutatingWebhookConfigurations()

	current, err := client.Get(
		ctx,
		WebhookConfigurationName,
		metav1.GetOptions{},
	)

	if apierrors.IsNotFound(err) {
		if _, err := client.Create(
			ctx,
			desired,
			metav1.CreateOptions{},
		); err != nil {
			return fmt.Errorf(
				"create mutating webhook configuration: %w",
				err,
			)
		}

		return nil
	}

	if err != nil {
		return fmt.Errorf(
			"get mutating webhook configuration: %w",
			err,
		)
	}

	desired.ResourceVersion =
		current.ResourceVersion

	if _, err := client.Update(
		ctx,
		desired,
		metav1.UpdateOptions{},
	); err != nil {
		return fmt.Errorf(
			"update mutating webhook configuration: %w",
			err,
		)
	}

	return nil
}
