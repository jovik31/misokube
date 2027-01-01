//go:build misokube_test_bpffs

package loader

import (
	"bytes"
	"net/netip"
	"testing"

	"github.com/cilium/ebpf"
	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
)

// Run a Pod's own TC program with the same maps as the host's collector.
// BPF_PROG_TEST_RUN supplies ifindex 1 in the isolated network namespace.
func loadTenantIngress(t *testing.T, host *ebpf.Collection, id [64]byte) *ebpf.Program {
	t.Helper()
	spec, err := loadTcNative()
	if err != nil {
		t.Fatal(err)
	}
	if err := spec.Variables["my_tenant"].Set(id); err != nil {
		t.Fatal(err)
	}
	m := host.Maps
	shared := map[string]*ebpf.Map{"tc_podIDs": m["tc_podIDs"], serviceSelectorsName: m[serviceSelectorsName]}
	for _, pin := range natPins {
		shared[pin.spec.Name] = m[pin.spec.Name]
	}
	for _, entry := range spec.Maps {
		entry.Pinning = ebpf.PinNone
	}
	pod, err := ebpf.NewCollectionWithOptions(spec, ebpf.CollectionOptions{MapReplacements: shared})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pod.Close)
	return pod.Programs["tc_firewall_ingress"]
}

func checkInfrastructureQuota(t *testing.T, host *ebpf.Collection) {
	const tenant = "infra-client"
	id, _ := tcFirewallTenantConstants(tenant)
	ingress := loadTenantIngress(t, host, id)
	m := host.Maps
	f := nativeFlowTest{t: t, coll: host, snapshot: nativeFixture()}
	s := &f.snapshot
	client := s.Sources[0].IP
	s.Sources[0].Tenant, s.Sources[0].IfIndex, s.Members[0].IfIndex = tenant, 1, 1
	putDirectValue(t, m["tc_podIDs"], addressWord(client), tcPodIDValue{Tenant: id, VethIfindex: 1})
	dns := s.Frontends[0]
	dns.Infrastructure = true
	s.VIPs[0].Tenant = defaultTenantName
	system, _ := tcFirewallTenantConstants(defaultTenantName)
	backend := dns.Targets[0]
	putDirectValue(t, m["tc_podIDs"], addressWord(backend.IP), tcPodIDValue{Tenant: system, VethIfindex: backend.IfIndex})

	// The same client can reach ordinary UDP/53 and TCP/443 frontends.
	// Only the shared DNS frontend carries the infrastructure marker.
	ordinary := s.Frontends[0]
	ordinary.VIP = netip.MustParseAddr("10.96.0.61")
	target := ServiceTarget{IP: netip.MustParseAddr("10.244.1.61"), IfIndex: 61, Port: 53}
	putDirectValue(t, m["tc_podIDs"], addressWord(target.IP), tcPodIDValue{Tenant: id, VethIfindex: target.IfIndex})
	ordinary.Targets = []ServiceTarget{target}
	tls := ordinary
	tls.Port, tls.Protocol = 443, unix.IPPROTO_TCP
	target.Port = 443
	tls.Targets = []ServiceTarget{target}
	s.VIPs = append(s.VIPs, ServiceVIP{IP: ordinary.VIP, Tenant: tenant})
	s.Frontends = []ServiceFrontend{dns, ordinary, tls}
	f.publish()
	limits := serviceTenantLimits{Flows: 1, Reservations: 1}
	putDirectValue(t, m["tc_svc_limits"], 0, limits)
	putDirectValue(t, m["tc_svc_lease"], 0, ^uint64(0))

	request := func(front ServiceFrontend, port uint16, want netlink.TcAct) statusTuple {
		t.Helper()
		key := statusTuple{Src: client.As4(), Dst: front.VIP.As4(), Sport: port, Dport: front.Port, Proto: front.Protocol}
		action, out, err := ingress.Test(masqPacket(key, false))
		if err != nil || netlink.TcAct(action) != want {
			t.Fatalf("request %+v: got %s (%v), want %s", key, netlink.TcAct(action), err, want)
		}
		if want == netlink.TC_ACT_SHOT {
			return statusTuple{}
		}
		var flow statusFlow
		if err := m["tc_svc_fwd"].Lookup(key, &flow); err != nil || flow.Wire.Dst != front.Targets[0].IP.As4() ||
			flow.Wire.Dport != front.Targets[0].Port || !bytes.Equal(out, masqPacket(flow.Wire, false)) {
			t.Fatalf("unexpected translation for %+v: %+v (%v)", key, flow, err)
		}
		return reverseTuple(flow.Wire)
	}
	quota := m["tc_svc_quota"]
	usage := func(flows, reservations, flowDrops, reservationDrops uint64) {
		t.Helper()
		want := serviceTenantUsage{Flows: flows, Reservations: reservations, FlowDrops: flowDrops, ReservationDrops: reservationDrops}
		var got serviceTenantUsage
		if err := quota.Lookup(id, &got); err != nil || got != want {
			t.Fatalf("client usage %+v (%v), want %+v", got, err, want)
		}
	}

	request(ordinary, 44001, netlink.TC_ACT_REDIRECT)
	request(ordinary, 44002, netlink.TC_ACT_SHOT)
	request(tls, 44003, netlink.TC_ACT_SHOT)
	// A replacement can transfer the active slot, but still needs a
	// second reservation. The ordinary frontend cannot use the reserve.
	s.Frontends[1].Generation++
	f.publish()
	request(ordinary, 44001, netlink.TC_ACT_SHOT)
	usage(1, 1, 2, 1)

	// Saturate the shared source-port range for this client and backend.
	// DNS can still claim its own fallback ports, leaving host ports alone.
	filler := statusTuple{Src: backend.IP.As4(), Dst: client.As4(), Sport: backend.Port, Proto: dns.Protocol}
	for filler.Dport = 10000; filler.Dport < 28000; filler.Dport++ {
		if err := m["tc_svc_ports"].Update(filler, serviceReservation{Release: 1}, ebpf.UpdateNoExist); err != nil {
			t.Fatal(err)
		}
	}
	first := request(dns, 44004, netlink.TC_ACT_REDIRECT)
	if first.Dport < 28000 || first.Dport >= 29000 {
		t.Fatalf("expected infrastructure fallback port, got %+v", first)
	}
	usage(2, 2, 2, 1)
	s.Frontends[0].Generation++
	f.publish()
	second := request(dns, 44004, netlink.TC_ACT_REDIRECT)
	if first == second {
		t.Fatal("DNS generation change reused a reserved reply tuple")
	}
	usage(2, 3, 2, 1)

	// Simulate one free slot in each reserve. A fresh query can take the
	// last slot, then each ceiling must independently stop the next one.
	const flowMax = 1 + serviceInfraFlowReserve
	const reservationMax = 1 + serviceInfraReservationReserve
	near := serviceTenantUsage{Flows: flowMax - 1, Reservations: reservationMax - 1, FlowDrops: 2, ReservationDrops: 1}
	if err := quota.Put(id, near); err != nil {
		t.Fatal(err)
	}
	request(dns, 44005, netlink.TC_ACT_REDIRECT)
	usage(flowMax, reservationMax, 2, 1)
	request(dns, 44006, netlink.TC_ACT_SHOT)
	usage(flowMax, reservationMax, 3, 1)
	near.Reservations, near.FlowDrops = reservationMax, 3
	if err := quota.Put(id, near); err != nil {
		t.Fatal(err)
	}
	request(dns, 44006, netlink.TC_ACT_SHOT)
	usage(flowMax-1, reservationMax, 3, 2)

	// Restart rebuilds the real counts from pinned charges, including
	// the transferred slot's old reservation, and retains drop counters.
	if err := restoreServiceQuotas(m); err != nil {
		t.Fatal(err)
	}
	putDirectValue(t, m["tc_svc_limits"], 0, limits)
	usage(3, 4, 3, 2)
	if request(dns, 44004, netlink.TC_ACT_REDIRECT) != second {
		t.Fatal("restart displaced the live DNS mapping")
	}

	// Only the retired DNS reservation may be released after the quiet period.
	collect := func() {
		t.Helper()
		if err := runServiceCollector(host.Programs["tc_svc_gc"]); err != nil {
			t.Fatal(err)
		}
	}
	collect()
	var hold serviceReservation
	if err := m["tc_svc_ports"].Lookup(first, &hold); err != nil || hold.Release == 0 {
		t.Fatalf("missing retiring DNS reservation: %+v (%v)", hold, err)
	}
	hold.Release = 1
	if err := m["tc_svc_ports"].Put(first, hold); err != nil {
		t.Fatal(err)
	}
	collect()
	usage(3, 3, 3, 2)
	if request(dns, 44004, netlink.TC_ACT_REDIRECT) != second {
		t.Fatal("collection displaced the live DNS mapping")
	}

	// A new allocation at the same VIP cannot inherit the old DNS
	// exception by transferring its active slot into an ordinary flow.
	s.Frontends[0].Infrastructure = false
	s.Frontends[0].Generation++
	f.publish()
	request(dns, 44004, netlink.TC_ACT_SHOT)
	usage(3, 3, 4, 2)

	// A classified frontend still requires authorization.
	s.Frontends[0].Infrastructure = true
	s.Members = nil
	f.publish()
	request(dns, 44004, netlink.TC_ACT_SHOT)
	usage(3, 3, 4, 2)
}
