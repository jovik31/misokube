package loader

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/netip"
	"slices"
	"time"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

type serviceStatus struct {
	Mode            string                       `json:"mode"`
	MapID           ebpf.MapID                   `json:"mapID"`
	LeaseActive     bool                         `json:"leaseActive"`
	LeaseSeconds    int64                        `json:"leaseSeconds"`
	Generations     map[string]uint32            `json:"generations"`
	Sources         []string                     `json:"sources"`
	HostFrontends   []string                     `json:"hostFrontends"`
	Counters        map[string]uint64            `json:"counters"`
	Flows           []flowStatus                 `json:"flows"`
	MasqueradeFlows []masqueradeStatus           `json:"masqueradeFlows"`
	TenantLimits    serviceTenantLimits          `json:"tenantLimits"`
	TenantQuotas    map[string]tenantQuotaStatus `json:"tenantQuotas"`
	TenantReserve   serviceTenantLimits          `json:"tenantInfrastructureReserve"`
	NodeQuota       tenantQuotaStatus            `json:"nodeQuota"`
	NodeReserve     serviceTenantLimits          `json:"nodeInfrastructureReserve"`
}

type tenantQuotaStatus struct {
	serviceTenantLimits
	serviceTenantUsage
}

type masqueradeStatus struct {
	Protocol    string `json:"protocol"`
	Client      string `json:"client"`
	Destination string `json:"destination"`
	Translated  string `json:"translated"`
	TCPState    string `json:"tcpState,omitempty"`
}

type flowStatus struct {
	Protocol   string `json:"protocol"`
	Client     string `json:"client"`
	Frontend   string `json:"frontend"`
	Backend    string `json:"backend"`
	Translated string `json:"translated"`
	Generation uint32 `json:"generation"`
	TCPState   string `json:"tcpState,omitempty"`
}

// WriteServiceStatus reads existing pins without starting the agent, creating
// maps, or renewing the lease. A failed read must never look like withdrawal.
func WriteServiceStatus(w io.Writer) error {
	s := serviceStatus{
		Mode: "ebpf", LeaseSeconds: int64(NativeServiceLease / time.Second),
		Generations: map[string]uint32{}, Sources: []string{}, HostFrontends: []string{},
		Counters: map[string]uint64{}, Flows: []flowStatus{}, MasqueradeFlows: []masqueradeStatus{},
	}
	for _, reader := range []struct {
		name string
		read func(*ebpf.Map) error
	}{
		{serviceSelectorsName, s.readSelectors},
		{"tc_svc_stats", s.readCounters},
		{"tc_svc_life", s.readLifecycle},
		{"tc_svc_limits", s.readLimits},
		{"tc_svc_quota", s.readQuotas},
		{"tc_svc_fwd", s.readFlows},
		{"tc_svc_lease", s.readLease},
	} {
		if err := readServicePin(context.Background(), reader.name, reader.read); err != nil {
			return err
		}
	}
	return json.NewEncoder(w).Encode(s)
}

func (s *serviceStatus) readLimits(m *ebpf.Map) error {
	return m.Lookup(uint32(0), &s.TenantLimits)
}

func (s *serviceStatus) readQuotas(m *ebpf.Map) error {
	var metrics ServiceMetrics
	if err := metrics.readQuotas(context.Background(), m); err != nil {
		return err
	}
	s.TenantQuotas = make(map[string]tenantQuotaStatus)
	s.TenantReserve, s.NodeReserve = metrics.TenantReserve, metrics.NodeReserve
	s.NodeQuota = tenantQuotaStatus{metrics.NodeLimits, metrics.NodeQuota}
	for tenant, usage := range metrics.TenantQuotas {
		s.TenantQuotas[tenant] = tenantQuotaStatus{s.TenantLimits, usage}
	}
	return nil
}

func (s *serviceStatus) readLease(m *ebpf.Map) error {
	remaining, err := readServiceLease(m)
	s.LeaseActive = remaining > 0
	return err
}

func (s *serviceStatus) readCounters(m *ebpf.Map) error {
	info, err := m.Info()
	if err != nil {
		return err
	}
	id, ok := info.ID()
	if !ok || id == 0 {
		return fmt.Errorf("missing counter map ID")
	}
	s.MapID = id
	// Indices match svc_outcome in service_nat.h.
	return s.addCounters(m, []string{
		"authorize_service_request", "drop_tenant_mismatch", "drop_unknown_vip",
		"drop_ungranted", "drop_lease", "drop_backend", "drop_reply", "drop_interface",
		"drop_state", "drop_egress", "authorize_service_reply", "drop_packet",
	})
}

func (s *serviceStatus) readLifecycle(m *ebpf.Map) error {
	// Indices match svc_event in service_flow.h.
	return s.addCounters(m, []string{
		"flow_created", "flow_replaced", "port_probes_exhausted", "port_reservation_failed",
		"flow_expired", "port_released", "flow_update_busy",
	})
}

func (s *serviceStatus) addCounters(m *ebpf.Map, names []string) error {
	for i, name := range names {
		var values []uint64
		if err := m.Lookup(uint32(i), &values); err != nil {
			return err
		}
		for _, v := range values {
			s.Counters[name] += v
		}
	}
	return nil
}

func (s *serviceStatus) readSelectors(outer *ebpf.Map) error {
	// Hold a reference to one snapshot across concurrent selector swaps.
	var rows *ebpf.Map
	if err := outer.Lookup(uint32(0), &rows); err != nil {
		return err
	}
	defer rows.Close()
	var key selectorKey
	var value selectorValue
	it := rows.Iterate()
	for it.Next(&key, &value) {
		switch key.Kind {
		case rowSource:
			s.Sources = append(s.Sources, netip.AddrFrom4(key.IP).String())
		case rowGrant:
			s.Generations[netip.AddrFrom4(key.IP).String()] = value.Group
		case rowHost:
			s.HostFrontends = append(s.HostFrontends, statusProtocol(key.Protocol)+"/"+statusAddress(key.IP, key.Port))
		}
	}
	slices.Sort(s.Sources)
	s.Sources = slices.Compact(s.Sources)
	slices.Sort(s.HostFrontends)
	return it.Err()
}

// Layouts match svc_tuple and svc_flow in service_nat.h. Addresses are in
// wire order and ports are already in host order.
type statusTuple struct {
	Src, Dst     [4]byte
	Sport, Dport uint16
	Proto        uint8
	Pad          [3]byte
}

type statusFlow struct {
	Wire       statusTuple
	Seen       uint64
	Generation uint32
	ClientIf   uint32
	Path       uint32
	State      uint32
}

// Keep in sync with service_flow.h. A reply is evidence of bidirectional
// traffic, not proof that the endpoints completed a TCP handshake.
func (f statusFlow) tcpState() string {
	if f.Wire.Proto != unix.IPPROTO_TCP {
		return ""
	}
	const (
		syn = 1 << iota
		reply
		finRequest
		finReply
		reset
	)
	switch {
	case f.State&reset != 0:
		return "reset"
	case f.State&(finRequest|finReply) == finRequest|finReply:
		return "closing"
	case f.State&finRequest != 0:
		return "client-fin"
	case f.State&finReply != 0:
		return "server-fin"
	case f.State&(syn|reply) == syn:
		return "opening"
	default:
		return "active"
	}
}

func (s *serviceStatus) readFlows(m *ebpf.Map) error {
	var key statusTuple
	var f statusFlow
	it := m.Iterate()
	for it.Next(&key, &f) {
		if f.Path == uint32(ServiceMasquerade) {
			s.MasqueradeFlows = append(s.MasqueradeFlows, masqueradeStatus{
				Protocol: statusProtocol(key.Proto), Client: statusAddress(key.Src, key.Sport),
				Destination: statusAddress(key.Dst, key.Dport), Translated: statusAddress(f.Wire.Src, f.Wire.Sport),
				TCPState: f.tcpState(),
			})
			continue
		}
		if f.Path != uint32(ServicePod) {
			continue
		}
		s.Flows = append(s.Flows, flowStatus{
			Protocol:   statusProtocol(key.Proto),
			Client:     statusAddress(key.Src, key.Sport),
			Frontend:   statusAddress(key.Dst, key.Dport),
			Backend:    statusAddress(f.Wire.Dst, f.Wire.Dport),
			Translated: statusAddress(f.Wire.Src, f.Wire.Sport),
			Generation: f.Generation,
			TCPState:   f.tcpState(),
		})
	}
	slices.SortFunc(s.Flows, func(a, b flowStatus) int {
		return cmp.Or(cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.Client, b.Client), cmp.Compare(a.Frontend, b.Frontend))
	})
	slices.SortFunc(s.MasqueradeFlows, func(a, b masqueradeStatus) int {
		return cmp.Or(cmp.Compare(a.Protocol, b.Protocol), cmp.Compare(a.Client, b.Client), cmp.Compare(a.Destination, b.Destination))
	})
	return it.Err()
}

func statusAddress(ip [4]byte, port uint16) string {
	return netip.AddrPortFrom(netip.AddrFrom4(ip), port).String()
}

func statusProtocol(proto uint8) string {
	switch proto {
	case unix.IPPROTO_TCP:
		return "tcp"
	case unix.IPPROTO_UDP:
		return "udp"
	case unix.IPPROTO_ICMP:
		return "icmp"
	}
	return fmt.Sprint(proto)
}
