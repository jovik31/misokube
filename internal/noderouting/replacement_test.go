package noderouting

import (
	"net/netip"
	"testing"

	"github/misokube/pkg/network"
)

type replaceableLink struct {
	*fakeNetwork
	index int
}

func (l *replaceableLink) EnsureVXLAN(config network.VXLANConfig) (network.VXLANLink, error) {
	link, err := l.fakeNetwork.EnsureVXLAN(config)
	link.IfIndex = l.index
	return link, err
}

func TestReplacementTunnelNeedsProgram(t *testing.T) {
	link := &replaceableLink{fakeNetwork: newFakeNetwork(t), index: 17}
	r, err := New(link, DefaultConfig(1450))
	if err != nil {
		t.Fatal(err)
	}
	var attached int
	r.attachNodeProgram = func(string) (nodeProgram, error) {
		attached = link.index
		return &fakeProgram{}, nil
	}
	r.setVXLANIfIndex = func(int) error { return nil }
	for _, idx := range []int{17, 18} {
		link.index = idx
		local, err := r.EnsureLocal(netip.MustParsePrefix("10.244.1.0/24"), netip.MustParseAddr("172.18.0.2"))
		if err != nil {
			t.Fatal(err)
		}
		if local.IfIndex != idx || attached != idx {
			t.Errorf("observed index %d, reported %d, attached %d", idx, local.IfIndex, attached)
		}
	}
}
