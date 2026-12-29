package webhook

import (
	"bytes"
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/kubernetes/fake"
)

func TestEnsureMutatingWebhookConfiguration(
	t *testing.T,
) {
	client := fake.NewClientset()

	caBundle := []byte("test-ca")

	if err := EnsureMutatingWebhookConfiguration(
		context.Background(),
		client,
		"default",
		caBundle,
	); err != nil {
		t.Fatal(err)
	}

	config, err := client.
		AdmissionregistrationV1().
		MutatingWebhookConfigurations().
		Get(
			context.Background(),
			WebhookConfigurationName,
			metav1.GetOptions{},
		)

	if err != nil {
		t.Fatal(err)
	}

	if len(config.Webhooks) != 1 {
		t.Fatalf(
			"got %d webhooks, want 1",
			len(config.Webhooks),
		)
	}

	got := config.Webhooks[0]
	if got.ObjectSelector != nil || got.NamespaceSelector != nil {
		t.Fatal("Pod admission must cover every Pod so workload labels cannot bypass tenant checks")
	}
	if len(got.MatchConditions) != 0 {
		t.Fatal("legacy installation in default must not skip Pod admission")
	}

	if got.ClientConfig.Service == nil {
		t.Fatal(
			"webhook Service reference is missing",
		)
	}

	if got.ClientConfig.Service.Name !=
		WebhookServiceName {
		t.Fatalf(
			"got Service %q, want %q",
			got.ClientConfig.Service.Name,
			WebhookServiceName,
		)
	}

	if got.ClientConfig.Service.Namespace !=
		"default" {
		t.Fatalf(
			"got namespace %q, want default",
			got.ClientConfig.Service.Namespace,
		)
	}

	if !bytes.Equal(
		got.ClientConfig.CABundle,
		caBundle,
	) {
		t.Fatal(
			"webhook CA bundle does not match",
		)
	}

	if got.FailurePolicy == nil ||
		*got.FailurePolicy !=
			admissionregistrationv1.Fail {
		t.Fatal(
			"webhook failure policy must be Fail",
		)
	}

	if len(got.Rules) != 1 || len(got.Rules[0].Operations) != 2 ||
		got.Rules[0].Operations[0] != admissionregistrationv1.Create ||
		got.Rules[0].Operations[1] != admissionregistrationv1.Update {
		t.Fatalf("Pod admission must validate CREATE and UPDATE, got rules %+v", got.Rules)
	}
}

func TestRecoveryConditionFollowsWebhookRegistration(t *testing.T) {
	client := fake.NewClientset()
	configs := client.AdmissionregistrationV1().MutatingWebhookConfigurations()
	// Reconcile the same registration through installation, CA rotation
	// and migration. A stale exception must not survive the move.
	for _, step := range []struct {
		namespace string
		ca        string
		recovery  bool
	}{
		{"default", "first", false},
		{"misokube-system", "first", true},
		{"misokube-system", "rotated", true},
		{"misokube-system-copy", "rotated", false},
		{"misokube-system", "rotated", true},
		{"default", "rotated", false},
	} {
		if err := EnsureMutatingWebhookConfiguration(t.Context(), client, step.namespace, []byte(step.ca)); err != nil {
			t.Fatal(err)
		}
		config, err := configs.Get(t.Context(), WebhookConfigurationName, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if len(config.Webhooks) != 1 {
			t.Fatalf("%s: expected one admission webhook", step.namespace)
		}
		hook := config.Webhooks[0]
		if hook.ClientConfig.Service == nil || hook.ClientConfig.Service.Namespace != step.namespace ||
			string(hook.ClientConfig.CABundle) != step.ca {
			t.Fatalf("%s: stale admission service or trust bundle", step.namespace)
		}
		if hook.FailurePolicy == nil || *hook.FailurePolicy != admissionregistrationv1.Fail ||
			hook.NamespaceSelector != nil || hook.ObjectSelector != nil {
			t.Fatalf("%s: registration weakened Pod admission", step.namespace)
		}
		if !step.recovery {
			if len(hook.MatchConditions) != 0 {
				t.Fatalf("%s: recovery exception outside the platform Namespace", step.namespace)
			}
			continue
		}
		if len(hook.MatchConditions) != 1 || hook.MatchConditions[0].Expression != requirePodAdmission {
			t.Fatalf("%s: missing or additional admission exception", step.namespace)
		}
	}
}

// Recovery depends on a separate API-server policy continuing to protect
// controller templates while Pod admission cannot reach its Service.
func TestRecoveryControllersCoveredByPlatformPolicy(t *testing.T) {
	file, err := os.Open("../../config/admission/platform.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	decoder := yaml.NewYAMLOrJSONDecoder(file, 4096)
	var policy admissionregistrationv1.ValidatingAdmissionPolicy
	var binding admissionregistrationv1.ValidatingAdmissionPolicyBinding
	if err := decoder.Decode(&policy); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&binding); err != nil {
		t.Fatal(err)
	}
	if policy.Name != "misokube-platform-workloads" || policy.Spec.FailurePolicy == nil ||
		*policy.Spec.FailurePolicy != admissionregistrationv1.Fail ||
		binding.Spec.PolicyName != policy.Name || binding.Spec.MatchResources != nil ||
		!slices.Contains(binding.Spec.ValidationActions, admissionregistrationv1.Deny) {
		t.Fatal("the platform workload policy must deny untrusted writes independently of the webhook")
	}
	const namespace = "request.namespace == 'misokube-system'"
	if len(policy.Spec.MatchConditions) != 1 || policy.Spec.MatchConditions[0].Expression != namespace ||
		!strings.Contains(requirePodAdmission, namespace) {
		t.Fatal("recovery must be restricted to the protected platform Namespace")
	}
	if !slices.ContainsFunc(policy.Spec.Validations, func(rule admissionregistrationv1.Validation) bool {
		return strings.Contains(rule.Expression, "variables.controller ||") &&
			strings.Contains(rule.Expression, "name('misokube-platform-workloads').check('update').allowed()")
	}) || !slices.ContainsFunc(policy.Spec.Validations, func(rule admissionregistrationv1.Validation) bool {
		return strings.Contains(rule.Expression, "namespaceObject") &&
			strings.Contains(rule.Expression, "'misokube.com/tenant'") &&
			strings.Contains(rule.Expression, "'misokube.io/tenant'")
	}) {
		t.Fatal("platform admission must protect templates and deny Pod-supplied tenant identities")
	}
	match := policy.Spec.MatchConstraints
	if match == nil || match.NamespaceSelector != nil || match.ObjectSelector != nil || len(match.ExcludeResourceRules) != 0 {
		t.Fatal("the platform policy must cover all recovery workloads")
	}
	for _, resource := range []string{"deployments", "replicasets", "daemonsets", "pods"} {
		group := "apps"
		if resource == "pods" {
			group = ""
		}
		for _, op := range []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update} {
			if !slices.ContainsFunc(match.ResourceRules, func(r admissionregistrationv1.NamedRuleWithOperations) bool {
				return len(r.ResourceNames) == 0 && slices.Contains(r.APIGroups, group) &&
					slices.Contains(r.APIVersions, "v1") && slices.Contains(r.Resources, resource) &&
					slices.Contains(r.Operations, op) && r.Scope != nil && *r.Scope == admissionregistrationv1.NamespacedScope
			}) {
				t.Errorf("missing platform admission for %s %s", op, resource)
			}
		}
	}
	controller := ""
	for _, variable := range policy.Spec.Variables {
		if variable.Name == "controller" {
			controller = variable.Expression
		}
	}
	for _, name := range []string{"replicaset-controller", "daemon-set-controller"} {
		account := "'system:serviceaccount:kube-system:" + name + "'"
		if !strings.Contains(controller, account) || !strings.Contains(requirePodAdmission, account) {
			t.Errorf("controller identity differs across platform policy and webhook for %s", name)
		}
	}
}

func TestEnsureMutatingWebhookConfigurationUpdatesCA(
	t *testing.T,
) {
	oldCA := []byte("old-ca")
	newCA := []byte("new-ca")

	client := fake.NewClientset(
		&admissionregistrationv1.
			MutatingWebhookConfiguration{
			ObjectMeta: metav1.ObjectMeta{
				Name: WebhookConfigurationName,
			},
			Webhooks: []admissionregistrationv1.
				MutatingWebhook{
				{
					Name: "pods.misokube.com",
					ClientConfig: admissionregistrationv1.
						WebhookClientConfig{
						CABundle: oldCA,
					},
				},
			},
		},
	)

	if err := EnsureMutatingWebhookConfiguration(
		context.Background(),
		client,
		"default",
		newCA,
	); err != nil {
		t.Fatal(err)
	}

	config, err := client.
		AdmissionregistrationV1().
		MutatingWebhookConfigurations().
		Get(
			context.Background(),
			WebhookConfigurationName,
			metav1.GetOptions{},
		)

	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(
		config.Webhooks[0].
			ClientConfig.
			CABundle,
		newCA,
	) {
		t.Fatal(
			"webhook CA bundle was not updated",
		)
	}
}
