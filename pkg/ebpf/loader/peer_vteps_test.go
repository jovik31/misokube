package loader

import (
	"maps"
	"net/netip"
	"slices"
	"testing"
)

func TestPeerChanges(t *testing.T) {
	stable := netip.MustParseAddr("10.0.0.1")
	changed := netip.MustParseAddr("10.0.1.1")
	joined := netip.MustParseAddr("10.0.2.1")
	left := netip.MustParseAddr("10.0.3.1")
	peers := map[netip.Addr][6]byte{
		stable:  {2, 0, 0, 0, 0, 1},
		changed: {2, 0, 0, 0, 0, 2},
		joined:  {2, 0, 0, 0, 0, 3},
	}
	original := maps.Clone(peers)
	var changes peerChanges
	if err := changes.reset(peers); err != nil {
		t.Fatal(err)
	}
	for ip, mac := range peers {
		if err := changes.observe(ip.As4(), mac); err != nil {
			t.Fatal(err)
		}
	}
	if len(changes.add) != 0 || len(changes.remove) != 0 || !maps.Equal(peers, original) {
		t.Fatal("unchanged peer snapshot produced changes or modified expected identities")
	}

	if err := changes.reset(peers); err != nil {
		t.Fatal(err)
	}
	for _, ip := range []netip.Addr{stable, changed, left} {
		if err := changes.observe(ip.As4(), original[stable]); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(changes.remove, [][4]byte{changed.As4(), left.As4()}) ||
		!maps.Equal(changes.add, map[[4]byte][6]byte{changed.As4(): original[changed], joined.As4(): original[joined]}) {
		t.Fatalf("wrong peer changes: %+v", changes)
	}
	if !maps.Equal(peers, original) {
		t.Fatal("modified expected identities")
	}
	// A partial failure must never carry old edits into a new snapshot.
	if err := changes.reset(nil); err != nil || len(changes.add) != 0 || len(changes.remove) != 0 {
		t.Fatal("retained stale pending changes across reconciliations")
	}
}

func TestPeerChangesRejectInvalidInput(t *testing.T) {
	var changes peerChanges
	for _, ip := range []netip.Addr{{}, netip.IPv4Unspecified(), netip.IPv6Loopback(), netip.MustParseAddr("224.0.0.1")} {
		if err := changes.reset(map[netip.Addr][6]byte{ip: {}}); err == nil {
			t.Errorf("accepted invalid peer address %s", ip)
		}
	}
	peers := make(map[netip.Addr][6]byte)
	for i := 0; i <= peerVTEPsMaxEntries; i++ {
		peers[netip.AddrFrom4([4]byte{10, byte(i >> 8), byte(i), 1})] = [6]byte{}
	}
	if err := changes.reset(peers); err == nil {
		t.Fatal("accepted oversized peer table")
	}
}
