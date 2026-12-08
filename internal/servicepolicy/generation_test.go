package servicepolicy

import (
	"context"
	"encoding/json"
	"net/netip"
	"testing"

	"github/misokube/pkg/store"
	filestore "github/misokube/pkg/store/file"
	"k8s.io/apimachinery/pkg/types"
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
		got, err := serviceGenerations(ctx, state, map[netip.Addr]serviceLifetime{vip: {allocation: identity}})
		if err != nil || got[vip] != want {
			t.Fatalf("generations = %v, %v, want %s at generation %d", got, err, vip, want)
		}
	}
	check(original, 1)
	check(original, 1)
	check(replacement, 2)
	check(original, 3)
}

func TestGenerationChangesWhenBackendIPIsReused(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	vip := netip.MustParseAddr("10.96.0.19")
	first := netip.MustParseAddr("10.244.1.10")
	second := netip.MustParseAddr("10.244.2.11")
	identity := allocationIdentity{ServiceUID: "same-service"}

	for _, step := range []struct {
		backends map[netip.Addr]types.UID
		want     uint16
	}{
		{map[netip.Addr]types.UID{first: "old-pod"}, 1},
		{map[netip.Addr]types.UID{first: "old-pod", second: "other-pod"}, 1},
		{map[netip.Addr]types.UID{second: "other-pod"}, 1},
		{map[netip.Addr]types.UID{first: "new-pod", second: "other-pod"}, 2},
		{map[netip.Addr]types.UID{first: "new-pod", second: "other-pod"}, 2},
	} {
		state, err := filestore.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		got, err := serviceGenerations(ctx, state, map[netip.Addr]serviceLifetime{
			vip: {allocation: identity, backends: step.backends},
		})
		closeErr := state.Close()
		if err != nil || closeErr != nil || got[vip] != step.want {
			t.Fatalf("generations for %v = %v, %v, %v; want %d", step.backends, got, err, closeErr, step.want)
		}
	}
}

func TestServiceGenerationCannotResetDamagedState(t *testing.T) {
	ctx := context.Background()
	state, err := filestore.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	vip := netip.MustParseAddr("10.96.0.19")
	for _, tc := range []struct {
		name   string
		stored []byte
	}{
		{"invalid record", []byte("{}")},
		{"truncated record", []byte("{")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := []byte(generationKeyPrefix + vip.String())
			if err := state.Update(ctx, func(tx store.WriteTx) error { return tx.Put(key, tc.stored) }); err != nil {
				t.Fatal(err)
			}
			replacement := map[netip.Addr]serviceLifetime{vip: {allocation: allocationIdentity{ServiceUID: "replacement"}}}
			if got, err := serviceGenerations(ctx, state, replacement); err == nil || len(got) != 0 {
				t.Fatalf("replacement received a generation: %v, %v", got, err)
			}
		})
	}
}

func TestServiceGenerationExhaustionSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	state, err := filestore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	vip := netip.MustParseAddr("10.96.0.19")
	otherVIP := netip.MustParseAddr("10.96.0.20")
	owner := allocationIdentity{ServiceUID: "original"}
	other := allocationIdentity{ServiceUID: "other"}
	last, err := json.Marshal(generationRecord{Allocation: owner, Number: maxGeneration})
	if err != nil {
		t.Fatal(err)
	}
	if err := state.Update(ctx, func(tx store.WriteTx) error {
		return tx.Put([]byte(generationKeyPrefix+vip.String()), last)
	}); err != nil {
		t.Fatal(err)
	}
	original := map[netip.Addr]serviceLifetime{vip: {allocation: owner}, otherVIP: {allocation: other}}
	if got, err := serviceGenerations(ctx, state, original); err != nil || got[vip] != maxGeneration || got[otherVIP] != 1 {
		t.Fatalf("unchanged allocations at the limit: %v, %v", got, err)
	}
	replacement := map[netip.Addr]serviceLifetime{
		vip: {allocation: allocationIdentity{ServiceUID: "replacement"}}, otherVIP: {allocation: other},
	}
	if got, err := serviceGenerations(ctx, state, replacement); err != nil || len(got) != 1 || got[otherVIP] != 1 {
		t.Fatalf("replacement after exhaustion: %v, %v", got, err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := filestore.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	if got, err := serviceGenerations(ctx, reopened, original); err != nil || len(got) != 1 || got[otherVIP] != 1 {
		t.Fatalf("retired VIP was authorized after reopening the store: %v, %v", got, err)
	}
}
