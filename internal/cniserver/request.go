package cniserver

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github/misokube/internal/podnetwork"
	"github/misokube/pkg/tenantmeta"
	"github/misokube/pkg/wire"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (s *Server) handleRequest(
	ctx context.Context,
	req *wire.Request,
) *wire.Response {
	if req == nil {
		return failure(
			"invalid request: request is nil",
		)
	}

	switch req.Cmd {
	case wire.CmdADD:
		s.attachments.RLock()
		defer s.attachments.RUnlock()
		return s.handleAdd(ctx, req)

	case wire.CmdDEL:
		s.attachments.RLock()
		defer s.attachments.RUnlock()
		return s.handleDel(ctx, req)

	case wire.CmdCHECK:
		return s.handleCheck(ctx, req)

	case wire.CmdSTATUS:
		if s.authority.AttachmentEpoch() == 0 {
			return failure("worker policy is unavailable or stale")
		}
		return success("ready")

	case wire.CmdLIVE:
		// Avoid attachment locks and API calls. A policy withdrawal or a
		// failed refresh can still be evidence of a responsive worker.
		if s.authority.Live == nil || !s.authority.Live() {
			return failure("worker policy loop progress unavailable or stale")
		}
		return success("live")

	case wire.CmdGC, wire.CmdRecoverOrphan:
		if !s.attachments.TryLock() {
			return failure("CNI operation in progress, retry recovery with a fresh inventory")
		}
		defer s.attachments.Unlock()
		return s.handleRecovery(ctx, req)

	case wire.CmdListOrphans:
		return s.listOrphans(ctx)

	default:
		return failure(
			fmt.Sprintf(
				"unsupported CNI command %q",
				req.Cmd,
			),
		)
	}
}

func (s *Server) handleAdd(
	ctx context.Context,
	req *wire.Request,
) *wire.Response {
	if err := validateAddRequest(req); err != nil {
		return failure(err.Error())
	}

	if err := ctx.Err(); err != nil {
		return failure(err.Error())
	}

	epoch := s.authority.AttachmentEpoch()
	if epoch == 0 {
		return failure("worker policy is unavailable or stale")
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	tenantID, err := s.authorizeAdd(readCtx, req)
	cancel()
	if err != nil {
		return failure(err.Error())
	}
	if s.authority.AttachmentEpoch() != epoch {
		return failure("worker policy changed during attachment authorization")
	}
	attachment := podnetwork.Request{
		ContainerID: req.ContainerID, NetNS: req.NetNS, IfName: req.IfName,
		PodUID: req.PodUID, TenantID: tenantID,
	}
	result, err := s.podNetwork.AddPod(ctx, attachment)
	if err != nil {
		return failure(fmt.Sprintf("add Pod network: %v", err))
	}
	// A concurrent withdrawal must not leave a newly attached workload.
	if s.authority.AttachmentEpoch() != epoch {
		cleanupCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		if err := s.podNetwork.DelPod(cleanupCtx, attachment); err != nil {
			return failure(fmt.Sprintf("worker fenced during ADD, cleanup failed: %v", err))
		}
		return failure("worker fenced during ADD")
	}

	encoded, err := encodeAddResult(
		s.defaultCNIVersion,
		req.CNIVersion,
		req,
		result,
	)
	if err != nil {
		return failure(
			fmt.Sprintf(
				"encode CNI result: %v",
				err,
			),
		)
	}

	return &wire.Response{
		OK:      true,
		Message: "add ok",
		Result:  encoded,
	}
}

// Read each identity directly. An informer may still contain the last
// valid assignment after a partition, even before the next refresh fails.
func (s *Server) authorizeAdd(ctx context.Context, req *wire.Request) (string, error) {
	a := s.authority
	pod, err := a.Core.Pods(req.PodNamespace).Get(ctx, req.PodName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("verify Pod: %w", err)
	}
	if string(pod.UID) != req.PodUID || pod.DeletionTimestamp != nil ||
		pod.Spec.HostNetwork || pod.Spec.NodeName != s.nodeName {
		return "", fmt.Errorf("pod %s/%s is not a live local attachment for UID %s", req.PodNamespace, req.PodName, req.PodUID)
	}
	namespace, err := a.Core.Namespaces().Get(ctx, pod.Namespace, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("verify Namespace: %w", err)
	}
	if namespace.DeletionTimestamp != nil || namespace.Status.Phase == corev1.NamespaceTerminating {
		return "", fmt.Errorf("cannot attach in a terminating Namespace")
	}
	id, err := tenantmeta.TenantForPod(pod, namespace)
	if err != nil || id == tenantmeta.DefaultTenant {
		return id, err
	}
	tenant, err := a.Tenants.Get(ctx, id, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("verify Tenant: %w", err)
	}
	if tenant.DeletionTimestamp != nil || !slices.Contains(tenant.Status.AssignedNodes, s.nodeName) {
		return "", fmt.Errorf("tenant %q has no active assignment on %q", id, s.nodeName)
	}
	node, err := a.Core.Nodes().Get(ctx, s.nodeName, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("verify Node: %w", err)
	}
	if node.UID != a.NodeUID || node.DeletionTimestamp != nil ||
		node.Labels[tenantmeta.NodeVTEPReadyLabel] != "true" || node.Labels[tenantmeta.NodePolicyReadyLabel] != "true" ||
		!tenantmeta.HasTenant(node.Labels, id) {
		return "", fmt.Errorf("node %q is not authorized for Tenant %q", s.nodeName, id)
	}
	return id, ctx.Err()
}

func (s *Server) handleDel(
	ctx context.Context,
	req *wire.Request,
) *wire.Response {
	if err := validateDeleteRequest(req); err != nil {
		return failure(err.Error())
	}

	if err := ctx.Err(); err != nil {
		return failure(err.Error())
	}

	// DEL does not read Pod metadata.
	// The Pod can be deleted before CNI DEL runs.
	if err := s.podNetwork.DelPod(
		ctx,
		podnetwork.Request{
			ContainerID: req.ContainerID,
			NetNS:       req.NetNS,
			IfName:      req.IfName,
		},
	); err != nil {
		return failure(
			fmt.Sprintf(
				"delete Pod network: %v",
				err,
			),
		)
	}

	return success("del ok")
}

func (s *Server) handleCheck(
	ctx context.Context,
	req *wire.Request,
) *wire.Response {
	if err := validateCheckRequest(req); err != nil {
		return failure(err.Error())
	}

	if err := ctx.Err(); err != nil {
		return failure(err.Error())
	}

	if err := s.podNetwork.CheckPod(
		ctx,
		podnetwork.Request{
			ContainerID: req.ContainerID,
			NetNS:       req.NetNS,
			IfName:      req.IfName,
		},
	); err != nil {
		return failure(
			fmt.Sprintf(
				"check Pod network: %v",
				err,
			),
		)
	}

	return success("check ok")
}

func validateAddRequest(
	req *wire.Request,
) error {
	if err := validateAttachment(req); err != nil {
		return err
	}

	if req.NetNS == "" {
		return fmt.Errorf(
			"invalid ADD request: network namespace is empty",
		)
	}

	if req.PodNamespace == "" {
		return fmt.Errorf(
			"invalid ADD request: Pod namespace is empty",
		)
	}

	if req.PodName == "" {
		return fmt.Errorf(
			"invalid ADD request: Pod name is empty",
		)
	}

	if req.PodUID == "" {
		return fmt.Errorf(
			"invalid ADD request: Pod UID is empty",
		)
	}

	return nil
}

func validateDeleteRequest(
	req *wire.Request,
) error {
	return validateAttachment(req)
}

func validateCheckRequest(
	req *wire.Request,
) error {
	if err := validateAttachment(req); err != nil {
		return err
	}

	if req.NetNS == "" {
		return fmt.Errorf(
			"invalid CHECK request: network namespace is empty",
		)
	}

	return nil
}

func validateAttachment(
	req *wire.Request,
) error {
	if req.ContainerID == "" {
		return fmt.Errorf(
			"invalid request: container ID is empty",
		)
	}

	if req.IfName == "" {
		return fmt.Errorf(
			"invalid request: interface name is empty",
		)
	}

	return nil
}

func success(
	message string,
) *wire.Response {
	return &wire.Response{
		OK:      true,
		Message: message,
	}
}

func failure(
	message string,
) *wire.Response {
	return &wire.Response{
		OK:      false,
		Message: message,
	}
}
