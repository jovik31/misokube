package loader

import (
	"net/netip"
	"testing"

	"github.com/cilium/ebpf"
)

func TestDNSBackendKeys(t *testing.T) {
	ip := netip.MustParseAddr("10.244.1.5")
	mappedIP := netip.MustParseAddr("::ffff:10.244.1.5")
	keys, err := dnsBackendKeys([]netip.Addr{ip, mappedIP})
	if err != nil || len(keys) != 1 {
		t.Fatalf("dnsBackendKeys() = %v, %v", keys, err)
	}
	for key := range keys {
		if got := u32ToIP(key).String(); got != ip.String() {
			t.Errorf("DNS backend key decoded to %q, want %s", got, ip)
		}
	}
	for _, value := range []string{"0.0.0.0", "127.0.0.1", "ff02::1", "fd00::4"} {
		if _, err := dnsBackendKeys([]netip.Addr{netip.MustParseAddr(value)}); err == nil {
			t.Errorf("dnsBackendKeys() accepted %s", value)
		}
	}
}

func TestDNSBackendMapInServiceObjects(t *testing.T) {
	for _, tt := range []struct {
		name string
		load func() (*ebpf.CollectionSpec, error)
		want bool
	}{
		{"Pod", loadTcFirewall, false},
		{"VXLAN", loadNodeRouter, false},
		{"Service Pod", loadTcFirewallService, true},
		{"Service VXLAN", loadNodeRouterService, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := tt.load()
			if err != nil {
				t.Fatal(err)
			}
			m, exists := spec.Maps[tcDNSBackendsName]
			if exists != tt.want {
				t.Fatalf("DNS map exists = %v, want %v", exists, tt.want)
			}
			if !exists {
				return
			}
			want := dnsBackendsMapSpec()
			if m.Type != want.Type || m.KeySize != want.KeySize || m.ValueSize != want.ValueSize ||
				m.MaxEntries != want.MaxEntries || m.Flags != want.Flags || m.Pinning != want.Pinning {
				t.Fatalf("ELF DNS map = %+v, want ABI %+v", m, want)
			}
		})
	}
}
