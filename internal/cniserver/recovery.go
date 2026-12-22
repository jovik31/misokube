package cniserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github/misokube/internal/nodeipam"
	"github/misokube/pkg/wire"

	"github.com/containernetworking/cni/pkg/types"
	"github.com/containernetworking/cni/pkg/utils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	strictjson "sigs.k8s.io/json"
)

// Only the installed network's explicit valid-attachment array is evidence.
// libcni also sends a pre-correction spelling; it must agree if supplied.
func validAttachments(data []byte) (map[nodeipam.Owner]bool, error) {
	var conf struct {
		types.PluginConf
		Legacy        json.RawMessage `json:"cni.dev/attachments"`
		RuntimeConfig json.RawMessage `json:"runtimeConfig"`
	}
	if fields, err := strictjson.UnmarshalStrict(data, &conf); err != nil || len(fields) != 0 {
		return nil, fmt.Errorf("invalid CNI GC configuration: %w", errors.Join(append(fields, err)...))
	}
	if conf.CNIVersion != "1.1.0" || conf.Name != "tenantcni" || conf.Type != "tenantcni" || conf.ValidAttachments == nil {
		return nil, errors.New("GC requires tenantcni 1.1.0 and an explicit cni.dev/valid-attachments array")
	}
	if conf.Legacy != nil {
		var legacy []types.GCAttachment
		if fields, err := strictjson.UnmarshalStrict(conf.Legacy, &legacy); err != nil || len(fields) != 0 ||
			legacy == nil || !slices.Equal(legacy, conf.ValidAttachments) {
			return nil, errors.New("conflicting CNI GC attachment arrays")
		}
	}
	valid := make(map[nodeipam.Owner]bool, len(conf.ValidAttachments))
	for _, a := range conf.ValidAttachments {
		owner := nodeipam.Owner{ContainerID: a.ContainerID, IfName: a.IfName}
		if utils.ValidateContainerID(a.ContainerID) != nil || utils.ValidateInterfaceName(a.IfName) != nil || valid[owner] {
			return nil, fmt.Errorf("invalid or duplicate GC attachment %q/%q", a.ContainerID, a.IfName)
		}
		valid[owner] = true
	}
	return valid, nil
}

type podInventory struct {
	uids map[string]bool
	ips  map[string]bool
}

// The default resource version requests most-recent consistency. Include
// terminating Pods and all their IPs, not just running workloads.
func (s *Server) localPods(ctx context.Context) (podInventory, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var out podInventory
	node, err := s.authority.Core.Nodes().Get(ctx, s.nodeName, metav1.GetOptions{})
	if err != nil {
		return out, fmt.Errorf("verify local Node: %w", err)
	}
	if node.UID != s.authority.NodeUID || node.DeletionTimestamp != nil {
		return out, errors.New("local Node registration changed")
	}
	pods, err := s.authority.Core.Pods("").List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", s.nodeName).String(),
	})
	if err != nil {
		return out, fmt.Errorf("verify local Pods: %w", err)
	}
	// The host-networked daemon itself should always be present.
	if len(pods.Items) == 0 || pods.Continue != "" || (pods.RemainingItemCount != nil && *pods.RemainingItemCount != 0) {
		return out, errors.New("empty or incomplete local Pod inventory")
	}
	out.uids = make(map[string]bool, len(pods.Items))
	out.ips = make(map[string]bool, len(pods.Items))
	for i := range pods.Items {
		pod := &pods.Items[i]
		if pod.UID == "" || pod.Spec.NodeName != s.nodeName || out.uids[string(pod.UID)] {
			return out, errors.New("ambiguous local Pod inventory")
		}
		out.uids[string(pod.UID)] = true
		out.ips[pod.Status.PodIP] = true
		for _, ip := range pod.Status.PodIPs {
			out.ips[ip.IP] = true
		}
	}
	return out, ctx.Err()
}

func (p podInventory) inUse(a nodeipam.Allocation) bool {
	return p.uids[a.PodUID] || p.ips[a.IP.String()]
}

// Old records were checked only for empty strings. Do not infer the
// absence of malformed identifiers from a runtime's valid inventory.
func knownOwner(a nodeipam.Allocation) bool {
	return a.IP.Is4() && utils.ValidateContainerID(a.Owner.ContainerID) == nil &&
		utils.ValidateInterfaceName(a.Owner.IfName) == nil && utils.ValidateContainerID(a.PodUID) == nil
}

func (s *Server) listOrphans(ctx context.Context) *wire.Response {
	allocations := s.podNetwork.Allocations()
	pods, err := s.localPods(ctx)
	report := wire.OrphanReport{Owners: []wire.Orphan{}}
	if err != nil {
		report.Warning = fmt.Sprintf("cannot verify owners, showing all active reservations: %v", err)
	}
	for _, a := range allocations {
		if err == nil && pods.uids[a.PodUID] {
			continue
		}
		owner := wire.Orphan{
			ContainerID: a.Owner.ContainerID, IfName: a.Owner.IfName,
			PodUID: a.PodUID, IP: a.IP.String(), AllocatedAt: a.AllocatedAt,
		}
		if age := time.Since(a.AllocatedAt); !a.AllocatedAt.IsZero() && age >= 0 {
			seconds := int64(age / time.Second)
			owner.AgeSeconds = &seconds
		}
		report.Owners = append(report.Owners, owner)
	}
	result, err := json.Marshal(report)
	if err != nil {
		return failure(err.Error())
	}
	return &wire.Response{OK: true, Result: result}
}

func (s *Server) handleRecovery(ctx context.Context, req *wire.Request) *wire.Response {
	var valid map[nodeipam.Owner]bool
	var err error
	if req.Cmd == wire.CmdGC {
		valid, err = validAttachments(req.GCInput)
		if err != nil {
			return failure(err.Error())
		}
	}
	allocations := s.podNetwork.Allocations()
	pods, err := s.localPods(ctx)
	if err != nil {
		return failure(err.Error())
	}
	if req.Cmd == wire.CmdRecoverOrphan {
		return s.recoverOrphan(ctx, req, allocations, pods)
	}

	// A live local attachment missing from the runtime's list may indicate
	// that the entire snapshot was truncated or taken for another network.
	for _, a := range allocations {
		if !knownOwner(a) {
			return failure(fmt.Sprintf("unrecognized owner for %s", a.IP))
		}
		if !valid[a.Owner] && pods.inUse(a) {
			return failure(fmt.Sprintf("incomplete GC inventory: Pod UID %s or IP %s still present", a.PodUID, a.IP))
		}
	}
	var failures []error
	for _, a := range allocations {
		if valid[a.Owner] {
			continue
		}
		if err := s.podNetwork.RetireOrphan(ctx, a, false); err != nil {
			failures = append(failures, fmt.Errorf("recover %s: %w", a.IP, err))
			continue
		}
		log.Printf("CNI GC retired orphan IP %s for Pod UID %s", a.IP, a.PodUID)
	}
	if err := errors.Join(failures...); err != nil {
		return failure(err.Error())
	}
	return &wire.Response{OK: true, Code: wire.GCComplete}
}

// The host operator supplies the result of a fresh local CRI sandbox list
// after selecting this specific allocation. Check that the inventory overlaps
// the local API (including host-network Pods) before trusting negative evidence.
func (s *Server) recoverOrphan(ctx context.Context, req *wire.Request, allocations []nodeipam.Allocation, pods podInventory) *wire.Response {
	o := req.Orphan
	if o == nil || len(req.Sandboxes) == 0 {
		return failure("missing owner or sandbox inventory")
	}
	seen := map[string]bool{}
	local := false
	for _, sandbox := range req.Sandboxes {
		if utils.ValidateContainerID(sandbox.ID) != nil || utils.ValidateContainerID(sandbox.PodUID) != nil || seen[sandbox.ID] {
			return failure("invalid or duplicate sandbox in inventory")
		}
		seen[sandbox.ID] = true
		if sandbox.ID == o.ContainerID || sandbox.PodUID == o.PodUID {
			return failure("sandbox or Pod UID still present in runtime")
		}
		local = local || pods.uids[sandbox.PodUID]
	}
	if !local {
		return failure("sandbox inventory has no local Pod UID")
	}
	for _, a := range allocations {
		if !knownOwner(a) || a.Owner.ContainerID != o.ContainerID || a.Owner.IfName != o.IfName ||
			a.PodUID != o.PodUID || a.IP.String() != o.IP || !a.AllocatedAt.Equal(o.AllocatedAt) {
			continue
		}
		if pods.inUse(a) {
			return failure("Pod UID or IP still present in Kubernetes")
		}
		if err := s.podNetwork.RetireOrphan(ctx, a, true); err != nil {
			return failure(err.Error())
		}
		log.Printf("operator retired orphan IP %s for Pod UID %s", a.IP, a.PodUID)
		return success("orphan retired")
	}
	return failure("unknown or changed owner")
}
