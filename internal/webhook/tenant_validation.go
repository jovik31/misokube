package webhook

import (
	"context"
	"encoding/json"
	"fmt"

	misokubev1 "github/misokube/pkg/api/misokube.com/v1"
	"github/misokube/pkg/tenantmeta"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (ws *WebhookServer) validateTenant(
	ctx context.Context,
	admissionRequest *admissionv1.AdmissionRequest,
) (*admissionv1.AdmissionResponse, error) {
	var tenant misokubev1.Tenant

	if err := json.Unmarshal(
		admissionRequest.Object.Raw,
		&tenant,
	); err != nil {
		return nil, fmt.Errorf(
			"decode Tenant: %w",
			err,
		)
	}

	if removesOnlyFinalizers(admissionRequest) {
		return createAdmissionResponse(true, tenantIsValid), nil
	}
	if _, err := tenantmeta.NodeTenantLabel(tenant.Name); err != nil {
		return createAdmissionResponse(false, err.Error()), nil
	}

	nodes, err := ws.kubernetesClientset.
		CoreV1().
		Nodes().
		List(
			ctx,
			metav1.ListOptions{},
		)
	if err != nil {
		return nil, fmt.Errorf(
			"list cluster nodes: %w",
			err,
		)
	}

	allowed, reason := checkNodeZones(
		nodes.Items,
		tenant.Status,
	)

	return createAdmissionResponse(
		allowed,
		reason,
	), nil
}
