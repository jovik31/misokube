package loader

import (
	"net/netip"
	"testing"

	"github.com/cilium/ebpf"
	"golang.org/x/sys/unix"
)

func TestNativeDeadlineBound(t *testing.T) {
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil {
		t.Fatal(err)
	}
	start := uint64(now.Nano())
	if err := validateNativeDeadline(start + uint64(NativeServiceLease)); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []uint64{0, start, start + 2*uint64(NativeServiceLease), ^uint64(0)} {
		if err := validateNativeDeadline(invalid); err == nil {
			t.Fatalf("accepted out-of-window deadline %d", invalid)
		}
	}
}

func nativeFixture() ServiceSnapshot {
	node := netip.MustParseAddr("192.0.2.1")
	client := netip.MustParseAddr("10.244.1.3")
	dns := netip.MustParseAddr("10.96.0.10")
	target := ServiceTarget{IP: netip.MustParseAddr("10.244.1.2"), Port: 53, IfIndex: 6}
	pod := ServiceFrontend{Path: ServicePod, VIP: dns, Port: 53, Protocol: unix.IPPROTO_UDP, Group: 3, Count: 1, Generation: 7, Targets: []ServiceTarget{target}}
	host := pod
	host.Path, host.Group, host.Generation = ServiceHost, 0, 9
	return ServiceSnapshot{
		CIDR: netip.MustParsePrefix("10.96.0.0/16"), NodeIP: node, VTEP: netip.MustParseAddr("10.244.1.1"),
		Frontends: []ServiceFrontend{pod, host, {Path: ServiceNodePort, VIP: node, Port: 30123, Protocol: unix.IPPROTO_TCP, Count: 1, Generation: 5,
			Targets: []ServiceTarget{{IP: netip.MustParseAddr("10.244.2.7"), Port: 8443, IfIndex: RemotePodIfIndex}}}},
		Members: []ServiceMember{{IP: client, IfIndex: 8, Group: 3}},
		Sources: []ServiceSource{{IP: client, IfIndex: 8, Tenant: "blue", API: netip.MustParseAddrPort("192.0.2.2:6443")}},
		VIPs:    []ServiceVIP{{IP: dns, Tenant: "red"}}, Nodes: []netip.Addr{node},
	}
}

func TestNativeSelectorLayout(t *testing.T) {
	s := nativeFixture()
	rows, err := nativeRows(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range s.Frontends {
		target := f.Targets[0]
		k := selectorKey{IP: f.VIP.As4(), Protocol: f.Protocol, Port: f.Port, Kind: rowSlot + f.Path, Group: 1}
		if got := rows[k]; got.Group != addressWord(target.IP) || got.Count != uint32(target.Port) {
			t.Fatalf("bad NAT slot %v: %v", k, got)
		}
		k.Kind, k.Group, k.IfIndex = rowGrant+f.Path, addressWord(target.IP), uint32(target.Port)
		if got := rows[k]; got.Group != f.Generation || got.Count != target.IfIndex {
			t.Fatalf("wrong path generation or attachment for %v: %v", k, got)
		}
	}
	src := s.Sources[0]
	k := selectorKey{IP: src.IP.As4(), IfIndex: src.IfIndex, Kind: rowSource}
	tenant := rows[k].Group
	if tenant == 0 || tenant == rows[selectorKey{IP: s.VIPs[0].IP.As4(), Kind: rowVIP}].Group {
		t.Fatal("tenant mismatch cannot be attributed")
	}
	k.Kind = rowLegacy
	if _, ok := rows[k]; ok {
		t.Fatal("restricted syncer received general egress")
	}
	k.Kind, k.Group, k.Port = rowAPI, addressWord(src.API.Addr()), src.API.Port()
	if _, ok := rows[k]; !ok {
		t.Fatal("missing explicit host API exception")
	}
	k.IfIndex++
	if _, ok := rows[k]; ok {
		t.Fatal("wrong client interface matched")
	}
	if _, ok := rows[selectorKey{Kind: rowNodePort, Port: 30123}]; !ok {
		t.Fatal("missing Pod NodePort denial")
	}
}

func TestNativeMasqueradeRows(t *testing.T) {
	s := nativeFixture()
	key := selectorKey{Kind: rowPodPrefix}
	rows, err := nativeRows(s)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := rows[key]; !ok || v != (selectorValue{}) {
		t.Fatalf("omitting the Pod CIDR must explicitly disable masquerading, got %v", v)
	}
	s.PodCIDR = netip.MustParsePrefix("10.244.0.0/16")
	s.Sources[0].Generation = 456
	rows, err = nativeRows(s)
	if err != nil {
		t.Fatal(err)
	}
	if v := rows[key]; v.Group != addressWord(s.PodCIDR.Addr()) || v.Count != addressWord(netip.MustParseAddr("255.255.0.0")) {
		t.Fatalf("unexpected masquerade range %v", v)
	}
	src := s.Sources[0]
	if rows[selectorKey{IP: src.IP.As4(), IfIndex: src.IfIndex, Kind: rowSource}].Count != src.Generation {
		t.Fatal("missing source generation")
	}
	for _, invalid := range []string{"::/64", "10.244.1.1/16", "10.0.0.0/8", "10.245.0.0/16", "0.0.0.0/0", "10.244.1.0/31"} {
		s.PodCIDR = netip.MustParsePrefix(invalid)
		if _, err := nativeRows(s); err == nil {
			t.Errorf("accepted invalid cluster Pod CIDR %s", invalid)
		}
	}
}

func TestNativeInvalidSnapshots(t *testing.T) {
	for name, change := range map[string]func(*ServiceSnapshot){
		"invalid node":              func(s *ServiceSnapshot) { s.NodeIP = s.Frontends[0].VIP },
		"zero generation":           func(s *ServiceSnapshot) { s.Frontends[0].Generation = 0 },
		"missing target":            func(s *ServiceSnapshot) { s.Frontends[0].Targets = nil },
		"nested VIP":                func(s *ServiceSnapshot) { s.Frontends[0].Targets[0].IP = s.Frontends[1].VIP },
		"foreign node":              func(s *ServiceSnapshot) { s.Frontends[2].VIP = netip.MustParseAddr("192.0.2.2") },
		"duplicate host":            func(s *ServiceSnapshot) { s.Frontends = append(s.Frontends, s.Frontends[1]) },
		"ambiguous source":          func(s *ServiceSnapshot) { s.Sources = append(s.Sources, s.Sources[0]) },
		"missing NodePort identity": func(s *ServiceSnapshot) { s.Frontends[2].Targets[0].IfIndex = 0 },
		"non TCP NodePort":          func(s *ServiceSnapshot) { s.Frontends[2].Protocol = unix.IPPROTO_UDP },
	} {
		t.Run(name, func(t *testing.T) {
			s := nativeFixture()
			change(&s)
			if _, err := nativeRows(s); err == nil {
				t.Fatal("accepted invalid snapshot")
			}
		})
	}
}

func TestNativeProgramsShareNATLayout(t *testing.T) {
	for _, load := range []func() (*ebpf.CollectionSpec, error){loadTcNative, loadNodeNative, loadHostNative} {
		spec, err := load()
		if err != nil {
			t.Fatal(err)
		}
		for _, pin := range natPins {
			got, want := spec.Maps[pin.spec.Name], pin.spec
			if got == nil || got.Type != want.Type || got.MaxEntries != want.MaxEntries ||
				got.KeySize != want.KeySize || got.ValueSize != want.ValueSize || got.Flags != want.Flags {
				t.Fatalf("incompatible map %v, want %v", got, want)
			}
		}
		for _, prog := range spec.Programs {
			for _, ins := range prog.Instructions {
				if ins.Reference() == "bpf_skb_ct_lookup" || ins.Reference() == "bpf_ct_release" {
					t.Fatalf("program %s still uses kernel conntrack", prog.Name)
				}
			}
		}
	}
}
