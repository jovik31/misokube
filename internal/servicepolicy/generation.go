package servicepolicy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"

	"github/misokube/pkg/store"
	"k8s.io/apimachinery/pkg/types"
)

const (
	generationKeyPrefix = "service-vip/"
	generationShift     = 16
	maxGeneration       = 1<<14 - 1
)

type generationStorage interface {
	Update(context.Context, func(store.WriteTx) error) error
}

type generationRecord struct {
	Allocation allocationIdentity       `json:"allocation"`
	Number     uint16                   `json:"generation"`
	Backends   map[netip.Addr]types.UID `json:"backends"`
	Exhausted  bool                     `json:"exhausted,omitempty"`
}

type serviceLifetime struct {
	allocation allocationIdentity
	backends   map[netip.Addr]types.UID
}

// Reserve generations durably before publishing the guard. Keep the last record
// when a VIP disappears so a delayed connection never matches a recycled tag.
// Exhausted VIPs have no verdict entry and stay retired across restarts.
func serviceGenerations(ctx context.Context, storage generationStorage, lifetimes map[netip.Addr]serviceLifetime) (map[netip.Addr]uint16, error) {
	return serviceGenerationsWithPrefix(ctx, storage, lifetimes, generationKeyPrefix)
}

// Host listeners can share a node address. Include their port in the durable
// key and keep their generations separate from managed Pod connections.
func serviceGenerationsWithPrefix[K interface {
	comparable
	String() string
}](ctx context.Context, storage generationStorage, lifetimes map[K]serviceLifetime, prefix string) (map[K]uint16, error) {
	if len(lifetimes) == 0 {
		return nil, nil
	}
	if storage == nil {
		return nil, fmt.Errorf("service generation storage is required")
	}
	result := make(map[K]uint16, len(lifetimes))
	err := storage.Update(ctx, func(tx store.WriteTx) error {
		for vip, lifetime := range lifetimes {
			key := []byte(prefix + vip.String())
			record, err := readGeneration(tx, key)
			if err != nil {
				return fmt.Errorf("read allocation for %s: %w", vip, err)
			}
			if record.Exhausted {
				continue
			}
			changed := false
			if record.Allocation != lifetime.allocation || reusedBackend(record.Backends, lifetime.backends) {
				if record.Number == maxGeneration {
					record.Exhausted = true
					record.Backends = nil
				} else {
					record = generationRecord{Allocation: lifetime.allocation, Number: record.Number + 1,
						Backends: make(map[netip.Addr]types.UID, len(lifetime.backends))}
				}
				changed = true
			}
			if !record.Exhausted {
				for ip, uid := range lifetime.backends {
					if record.Backends[ip] != uid {
						record.Backends[ip] = uid
						changed = true
					}
				}
				result[vip] = record.Number
			}
			if changed {
				encoded, err := json.Marshal(record)
				if err != nil {
					return err
				}
				if err := tx.Put(key, encoded); err != nil {
					return fmt.Errorf("persist allocation for %s: %w", vip, err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func reusedBackend(previous, current map[netip.Addr]types.UID) bool {
	// Upgrade older records once before granting access to Pod-backed Services.
	if previous == nil {
		return len(current) != 0
	}
	for ip, uid := range current {
		if old, seen := previous[ip]; seen && old != uid {
			return true
		}
	}
	return false
}

func readGeneration(tx store.ReadTx, key []byte) (generationRecord, error) {
	var record generationRecord
	value, err := tx.Get(key)
	if errors.Is(err, store.ErrNotFound) {
		return record, nil
	}
	if err != nil {
		return record, err
	}
	if err := json.Unmarshal(value, &record); err != nil {
		return record, fmt.Errorf("decode generation record: %w", err)
	}
	if record.Number == 0 || record.Number > maxGeneration || record.Allocation.ServiceUID == "" ||
		(record.Exhausted && record.Number != maxGeneration) {
		return record, fmt.Errorf("invalid generation record: %w", store.ErrCorrupt)
	}
	return record, nil
}
