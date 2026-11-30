package servicepolicy

import (
	"context"
	"encoding/json"
	"net/netip"
	"testing"

	"github/misokube/pkg/store"
	filestore "github/misokube/pkg/store/file"
)

func TestServiceGenerationPersistsAcrossRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vip := netip.MustParseAddr("10.96.0.19")
	original := allocationIdentity{ServiceUID: "original", AddressUID: "original-allocation", Tenant: "blue"}
	replacement := allocationIdentity{ServiceUID: "replacement", AddressUID: "replacement-allocation", Tenant: "green"}

	check := func(identity allocationIdentity, want uint16) {
		t.Helper()
		state, err := filestore.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = state.Close() }()
		got, err := serviceGenerations(ctx, state, map[netip.Addr]allocationIdentity{vip: identity})
		if err != nil || got[vip] != want {
			t.Fatalf("generations = %v, %v, want %s at generation %d", got, err, vip, want)
		}
	}
	check(original, 1)
	check(original, 1)
	check(replacement, 2)
	check(original, 3)
}

func TestServiceGenerationCannotWrapOrResetDamagedState(t *testing.T) {
	ctx := context.Background()
	state, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	vip := netip.MustParseAddr("10.96.0.19")
	owner := allocationIdentity{ServiceUID: "original"}
	last, err := json.Marshal(generationRecord{Allocation: owner, Number: maxGeneration})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		stored []byte
	}{
		{"last generation", last},
		{"invalid record", []byte("{}")},
		{"truncated record", []byte("{")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := []byte(generationKeyPrefix + vip.String())
			if err := state.Update(ctx, func(tx store.WriteTx) error { return tx.Put(key, tc.stored) }); err != nil {
				t.Fatal(err)
			}
			replacement := map[netip.Addr]allocationIdentity{vip: {ServiceUID: "replacement"}}
			if got, err := serviceGenerations(ctx, state, replacement); err == nil || len(got) != 0 {
				t.Fatalf("replacement received a generation: %v, %v", got, err)
			}
			if tc.name == "last generation" {
				got, err := serviceGenerations(ctx, state, map[netip.Addr]allocationIdentity{vip: owner})
				if err != nil || got[vip] != maxGeneration {
					t.Fatalf("existing allocation at the limit: %v, %v", got, err)
				}
			}
		})
	}
}
