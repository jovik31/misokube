package servicepolicy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"

	"github/misokube/pkg/store"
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
	Allocation allocationIdentity `json:"allocation"`
	Number     uint16             `json:"generation"`
}

// Reserve generations durably before publishing the guard. Keep the last record
// when a VIP disappears so a delayed connection never matches a recycled tag.
func serviceGenerations(ctx context.Context, storage generationStorage, allocations map[netip.Addr]allocationIdentity) (map[netip.Addr]uint16, error) {
	if len(allocations) == 0 {
		return nil, nil
	}
	if storage == nil {
		return nil, fmt.Errorf("service generation storage is required")
	}
	result := make(map[netip.Addr]uint16, len(allocations))
	err := storage.Update(ctx, func(tx store.WriteTx) error {
		for vip, allocation := range allocations {
			key := []byte(generationKeyPrefix + vip.String())
			record, err := readGeneration(tx, key)
			if err != nil {
				return fmt.Errorf("read allocation for %s: %w", vip, err)
			}
			if record.Allocation != allocation {
				if record.Number == maxGeneration {
					return fmt.Errorf("service generation space exhausted for %s", vip)
				}
				record = generationRecord{Allocation: allocation, Number: record.Number + 1}
				encoded, err := json.Marshal(record)
				if err != nil {
					return err
				}
				if err := tx.Put(key, encoded); err != nil {
					return fmt.Errorf("persist allocation for %s: %w", vip, err)
				}
			}
			result[vip] = record.Number
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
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
	if record.Number == 0 || record.Number > maxGeneration || record.Allocation.ServiceUID == "" {
		return record, fmt.Errorf("invalid generation record: %w", store.ErrCorrupt)
	}
	return record, nil
}
