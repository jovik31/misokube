package loader

import (
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

const (
	DefaultServiceTenantFlowLimit        = 8192
	DefaultServiceTenantReservationLimit = 16384

	// Match service_quota.h. The node caps apply to all tenant charges.
	serviceNodeFlowLimit           = 57344
	serviceNodeReservationLimit    = 114688
	serviceNodeInfraFlowReserve    = 4096
	serviceInfraFlowReserve        = 256
	serviceInfraReservationReserve = 2 * serviceInfraFlowReserve
)

// ServiceLimits holds admission limits for flows and translated reply tuples.
// The layouts of ServiceLimits and ServiceUsage match service_quota.h.
type ServiceLimits struct {
	Flows        uint32 `json:"flowLimit"`
	Reservations uint32 `json:"reservationLimit"`
}

// ServiceUsage counts outstanding charges and cumulative admission denials.
type ServiceUsage struct {
	Flows            uint64 `json:"flows"`
	Reservations     uint64 `json:"reservations"`
	FlowDrops        uint64 `json:"flowDrops"`
	ReservationDrops uint64 `json:"reservationDrops"`
}

type serviceTenantLimits = ServiceLimits
type serviceTenantUsage = ServiceUsage

type serviceCharge struct {
	Tenant   [64]byte
	Original statusTuple
	Active   uint32
}

var configuredTenantLimits atomic.Pointer[serviceTenantLimits]

// SetServiceTenantLimits sets the per-node budgets for the next Service
// hook installation. Lowering a limit leaves existing connections intact.
func SetServiceTenantLimits(flows, reservations uint32) error {
	if flows == 0 || flows >= 65536 || reservations < flows || reservations >= 131072 {
		return fmt.Errorf("invalid tenant Service limits: require 1..65535 flows and at least as many reservations, up to 131071")
	}
	configuredTenantLimits.Store(&serviceTenantLimits{Flows: flows, Reservations: reservations})
	return nil
}

func tenantLimits() serviceTenantLimits {
	if limits := configuredTenantLimits.Load(); limits != nil {
		return *limits
	}
	return serviceTenantLimits{Flows: DefaultServiceTenantFlowLimit, Reservations: DefaultServiceTenantReservationLimit}
}

func serviceQuotaPin(name string, key, value uint32) *tcMapPin {
	pin := servicePin(name, ebpf.Hash, key, value, 131072)
	pin.spec.Flags = unix.BPF_F_NO_PREALLOC
	return pin
}

// Bootstrap runs behind the deny-only guard, before the collector starts.
// Adopt live mappings created by an earlier release when their original
// binding is still available. Never infer a retiring owner's identity from
// a reused VIP or a selector group.
func adoptServiceCharges(maps map[string]*ebpf.Map) error {
	var reverse, request statusTuple
	var charge serviceCharge
	it := maps["tc_svc_rev"].Iterate()
	for it.Next(&reverse, &request) {
		err := maps["tc_svc_charge"].Lookup(reverse, &charge)
		if err == nil {
			continue
		}
		if !errors.Is(err, ebpf.ErrKeyNotExist) {
			return err
		}
		var flow statusFlow
		err = maps["tc_svc_fwd"].Lookup(request, &flow)
		if errors.Is(err, ebpf.ErrKeyNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if flow.Path == uint32(ServiceHost) || flow.Wire.Src != reverse.Dst || flow.Wire.Dst != reverse.Src ||
			flow.Wire.Sport != reverse.Dport || flow.Wire.Dport != reverse.Sport || flow.Wire.Proto != reverse.Proto {
			continue
		}
		ip := request.Src
		if flow.Path == uint32(ServiceNodePort) {
			ip = flow.Wire.Dst
		}
		var pod tcPodIDValue
		err = maps["tc_podIDs"].Lookup(ip, &pod)
		if err != nil && !errors.Is(err, ebpf.ErrKeyNotExist) {
			return err
		}
		// Masquerading was introduced after quota accounting. A missing
		// charge here can never be a legitimate pre-quota translation.
		if flow.Path == uint32(ServiceMasquerade) || err != nil || pod.Tenant[0] == 0 ||
			(flow.Path == uint32(ServicePod) && flow.ClientIf != pod.VethIfindex) {
			// Pod recovery can restore the binding later. Require a new
			// admission then, keeping the old reply tuple reserved for GC.
			if err := maps["tc_svc_fwd"].Delete(request); err != nil {
				return err
			}
			continue
		}
		entry := serviceCharge{Tenant: pod.Tenant, Original: request, Active: 1}
		if err := maps["tc_svc_charge"].Update(reverse, entry, ebpf.UpdateNoExist); err != nil {
			return err
		}
	}
	return it.Err()
}

// Rebuild gauges from the non-evicting charge map so a restart never
// resets a tenant's budget or loses a quiet-period hold. Reap inactive
// accounts only while packet writers are fenced.
func restoreServiceQuotas(maps map[string]*ebpf.Map) error {
	if err := adoptServiceCharges(maps); err != nil {
		return err
	}
	usage := make(map[[64]byte]serviceTenantUsage)
	var node serviceTenantUsage
	var reverse statusTuple
	var charge serviceCharge
	it := maps["tc_svc_charge"].Iterate()
	for it.Next(&reverse, &charge) {
		// The reverse LRU can lose an entry before the port pin is
		// recovered. Collection walks the port map, so every charge
		// needs a corresponding hold even if both LRUs lost the flow.
		if err := ensureServiceReservation(maps["tc_svc_ports"], reverse); err != nil {
			return err
		}
		q := usage[charge.Tenant]
		q.Reservations++
		q.Flows += uint64(charge.Active)
		usage[charge.Tenant] = q
		node.Reservations++
		node.Flows += uint64(charge.Active)
	}
	if err := it.Err(); err != nil {
		return err
	}
	// The zero key is reserved for the node aggregate. Rebuild from
	// actual pinned charges, including holds that outlived their flow.
	usage[[64]byte{}] = node
	quota := maps["tc_svc_quota"]
	var key [64]byte
	var prior serviceTenantUsage
	var inactive [][64]byte
	it = quota.Iterate()
	for it.Next(&key, &prior) {
		q, ok := usage[key]
		if !ok {
			inactive = append(inactive, key)
			continue
		}
		q.FlowDrops, q.ReservationDrops = prior.FlowDrops, prior.ReservationDrops
		usage[key] = q
	}
	if err := it.Err(); err != nil {
		return err
	}
	for _, k := range inactive {
		if err := quota.Delete(k); err != nil {
			return err
		}
	}
	for k, q := range usage {
		if err := quota.Put(k, q); err != nil {
			return err
		}
	}
	return maps["tc_svc_limits"].Put(uint32(0), tenantLimits())
}
