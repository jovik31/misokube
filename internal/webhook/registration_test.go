package webhook

import (
	"bytes"
	"context"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
