// Package beacon keeps an in-memory index of the latest beacon state.
//
// Every head update fetches the new state as SSZ, builds a fresh Index
// from it, and swaps it in atomically (read-copy-update). Readers call
// Indexer.Current and keep using the Index they got for as long as they
// need it. An Index is never modified after it is published.
package beacon

import (
	"fmt"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
)

// Index is an immutable view of one beacon state.
type Index struct {
	// Slot is the slot of the indexed state.
	Slot phase0.Slot
	// StateRoot is the root of the indexed state, or zero if it was
	// fetched by a named ID such as "head".
	StateRoot phase0.Root

	// TODO: validators, balances and the lookup maps the API serves from.
}

// BuildIndex builds an Index from a beacon state.
//
// Stub: it records only the slot and state root.
func BuildIndex(state *spec.VersionedBeaconState, stateRoot phase0.Root) (*Index, error) {
	slot, err := state.Slot()
	if err != nil {
		return nil, fmt.Errorf("read state slot: %w", err)
	}
	return &Index{Slot: slot, StateRoot: stateRoot}, nil
}
