// Package beacon keeps an in-memory index of the latest beacon state.
//
// Every head update fetches the new state as SSZ, builds a fresh Index
// from it, and swaps it in atomically (read-copy-update). Readers call
// Indexer.Current and keep using the Index they got for as long as they
// need it. An Index is never modified after it is published.
package beacon

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/deneb"
	"github.com/attestantio/go-eth2-client/spec/electra"
	"github.com/attestantio/go-eth2-client/spec/phase0"
)

// FarFutureEpoch is FAR_FUTURE_EPOCH, 2^64-1.
const FarFutureEpoch = phase0.Epoch(^uint64(0))

// Withdrawal credential prefixes whose last 20 bytes are an execution address.
const (
	prefixExecution   = 0x01
	prefixCompounding = 0x02
)

// Address is an execution-layer address.
type Address [20]byte

// Validator is one validator as of an Index's epoch.
type Validator struct {
	Index   phase0.ValidatorIndex
	Balance phase0.Gwei
	Status  apiv1.ValidatorState
	*phase0.Validator
}

// Index is an immutable view of one beacon state.
//
// It keeps the state's validator and balance lists, not the whole state,
// so the rest of the decoded state can be garbage-collected. Nothing may
// modify them, or the Validator values returned from them.
type Index struct {
	// Slot is the slot of the indexed state.
	Slot phase0.Slot
	// StateRoot is the root of the indexed state, or zero if it was
	// fetched by a named ID such as "head".
	StateRoot phase0.Root
	// Epoch is the epoch of Slot. Statuses are relative to it.
	Epoch phase0.Epoch
	// GenesisTime is the chain's genesis time.
	GenesisTime time.Time
	// SlotDuration is the chain's slot length. Set by the Indexer; zero
	// in an Index built by hand.
	SlotDuration time.Duration
	// Optimistic is whether the beacon node reported the state's execution
	// payload as not yet verified. Set by the Indexer.
	Optimistic bool

	// CoverageHash is the execution block hash up to which the state has
	// applied every execution request, deposits included: where the
	// deposit gap starts. HasCoverage is false before Electra, when
	// deposits reached the state another way, and the gap can't be used.
	CoverageHash phase0.Hash32
	HasCoverage  bool

	// ActiveValidators is the number of validators active at Epoch.
	ActiveValidators uint64
	// ActiveEffectiveBalance is the sum of active validators' effective
	// balances, in gwei.
	ActiveEffectiveBalance phase0.Gwei

	validators []*phase0.Validator
	balances   []phase0.Gwei

	byPubkey map[phase0.BLSPubKey]phase0.ValidatorIndex
	// byAddress holds validators with 0x01 or 0x02 credentials, keyed by
	// the credentials' last 20 bytes, in ascending index order.
	byAddress map[Address][]phase0.ValidatorIndex
	// byOtherCredentials holds every other validator (0x00 and unknown
	// prefixes), keyed by the full credentials, in ascending index order.
	// There are few of them: about 8,600 on Mainnet in December 2026.
	byOtherCredentials map[[32]byte][]phase0.ValidatorIndex

	// pendingDeposits holds the pubkeys in pending_deposits (Electra and
	// later); builders those in the builder registry (Gloas).
	pendingDeposits map[phase0.BLSPubKey]struct{}
	builders        map[phase0.BLSPubKey]struct{}
}

// BuildIndex builds an Index from a beacon state. slotsPerEpoch is the
// chain's SLOTS_PER_EPOCH, from the beacon node's spec.
func BuildIndex(state *spec.VersionedBeaconState, stateRoot phase0.Root, slotsPerEpoch uint64) (*Index, error) {
	if slotsPerEpoch == 0 {
		return nil, errors.New("SLOTS_PER_EPOCH is 0")
	}
	slot, err := state.Slot()
	if err != nil {
		return nil, fmt.Errorf("read state slot: %w", err)
	}
	genesis, err := genesisTime(state)
	if err != nil {
		return nil, fmt.Errorf("read state genesis time: %w", err)
	}
	validators, err := state.Validators()
	if err != nil {
		return nil, fmt.Errorf("read state validators: %w", err)
	}
	balances, err := state.ValidatorBalances()
	if err != nil {
		return nil, fmt.Errorf("read state balances: %w", err)
	}
	if len(balances) != len(validators) {
		return nil, fmt.Errorf("state has %d validators but %d balances", len(validators), len(balances))
	}

	idx := &Index{
		Slot:               slot,
		StateRoot:          stateRoot,
		Epoch:              phase0.Epoch(uint64(slot) / slotsPerEpoch),
		GenesisTime:        time.Unix(int64(genesis), 0).UTC(), //nolint:gosec // genesis times are far below 2^63
		validators:         validators,
		balances:           balances,
		byPubkey:           make(map[phase0.BLSPubKey]phase0.ValidatorIndex, len(validators)),
		byAddress:          make(map[Address][]phase0.ValidatorIndex),
		byOtherCredentials: make(map[[32]byte][]phase0.ValidatorIndex),
	}
	if err := idx.addDeposits(state); err != nil {
		return nil, err
	}
	for i, v := range validators {
		if v == nil {
			return nil, fmt.Errorf("state validator %d is nil", i)
		}
		vi := phase0.ValidatorIndex(i)
		idx.byPubkey[v.PublicKey] = vi
		if len(v.WithdrawalCredentials) != 32 {
			return nil, fmt.Errorf("validator %d has %d-byte withdrawal credentials", i, len(v.WithdrawalCredentials))
		}
		switch v.WithdrawalCredentials[0] {
		case prefixExecution, prefixCompounding:
			a := Address(v.WithdrawalCredentials[12:])
			idx.byAddress[a] = append(idx.byAddress[a], vi)
		default:
			c := [32]byte(v.WithdrawalCredentials)
			idx.byOtherCredentials[c] = append(idx.byOtherCredentials[c], vi)
		}
		if v.ActivationEpoch <= idx.Epoch && idx.Epoch < v.ExitEpoch {
			idx.ActiveValidators++
			idx.ActiveEffectiveBalance += v.EffectiveBalance
		}
	}
	return idx, nil
}

// addDeposits records the state's coverage hash, pending deposits and
// builders.
func (x *Index) addDeposits(state *spec.VersionedBeaconState) error {
	var pending []*electra.PendingDeposit
	var header *deneb.ExecutionPayloadHeader
	switch state.Version {
	case spec.DataVersionElectra:
		pending, header = state.Electra.PendingDeposits, state.Electra.LatestExecutionPayloadHeader
	case spec.DataVersionFulu:
		pending, header = state.Fulu.PendingDeposits, state.Fulu.LatestExecutionPayloadHeader
	case spec.DataVersionGloas:
		// Under Gloas a payload's requests are applied by the next beacon
		// block, so the coverage is latest_block_hash: the last payload a
		// block built on. latest_execution_payload_bid is the current
		// block's payload, whose requests are not applied yet.
		pending = state.Gloas.PendingDeposits
		x.CoverageHash, x.HasCoverage = state.Gloas.LatestBlockHash, true
		x.builders = make(map[phase0.BLSPubKey]struct{}, len(state.Gloas.Builders))
		for i, b := range state.Gloas.Builders {
			if b == nil {
				return fmt.Errorf("state builder %d is nil", i)
			}
			x.builders[b.PublicKey] = struct{}{}
		}
	default:
		return nil // before Electra: no coverage, so no deposit gap
	}
	if header != nil {
		x.CoverageHash, x.HasCoverage = header.BlockHash, true
	}
	x.pendingDeposits = make(map[phase0.BLSPubKey]struct{}, len(pending))
	for i, d := range pending {
		if d == nil {
			return fmt.Errorf("state pending deposit %d is nil", i)
		}
		x.pendingDeposits[d.Pubkey] = struct{}{}
	}
	return nil
}

// Deposited reports whether pk has reached the state: as a validator, in
// pending_deposits, or as a builder. A deposit in a block the state doesn't
// cover yet is not seen here: see the deposit gap.
func (x *Index) Deposited(pk phase0.BLSPubKey) bool {
	if _, ok := x.byPubkey[pk]; ok {
		return true
	}
	if _, ok := x.pendingDeposits[pk]; ok {
		return true
	}
	_, ok := x.builders[pk]
	return ok
}

// Validator returns the validator at index i, if there is one.
func (x *Index) Validator(i phase0.ValidatorIndex) (Validator, bool) {
	if i >= phase0.ValidatorIndex(len(x.validators)) {
		return Validator{}, false
	}
	v := x.validators[i]
	b := x.balances[i]
	return Validator{
		Index:     i,
		Balance:   b,
		Status:    apiv1.ValidatorToState(v, &b, x.Epoch, FarFutureEpoch),
		Validator: v,
	}, true
}

// ValidatorIndex returns the index of the validator with pubkey pk.
func (x *Index) ValidatorIndex(pk phase0.BLSPubKey) (phase0.ValidatorIndex, bool) {
	i, ok := x.byPubkey[pk]
	return i, ok
}

// ByWithdrawalAddress returns the validators with 0x01 or 0x02 withdrawal
// credentials ending in addr, in ascending index order. The caller must not
// modify the returned slice.
func (x *Index) ByWithdrawalAddress(addr Address) []phase0.ValidatorIndex {
	return x.byAddress[addr]
}

// ByWithdrawalCredentials returns up to limit validators whose withdrawal
// credentials equal creds, in ascending index order, skipping the first
// offset of them.
func (x *Index) ByWithdrawalCredentials(creds [32]byte, offset, limit int) []phase0.ValidatorIndex {
	if offset < 0 || limit <= 0 {
		return nil
	}
	switch creds[0] {
	case prefixExecution, prefixCompounding:
		// Both prefixes share an address bucket: keep the exact matches.
		// Bytes 1-11 are compared too: the deposit contract accepts any
		// credentials, so they need not be zero.
		var out []phase0.ValidatorIndex
		for _, vi := range x.byAddress[Address(creds[12:])] {
			if !bytes.Equal(x.validators[vi].WithdrawalCredentials, creds[:]) {
				continue
			}
			if offset > 0 {
				offset--
				continue
			}
			out = append(out, vi)
			if len(out) == limit {
				break
			}
		}
		return out
	default:
		return Page(x.byOtherCredentials[creds], offset, limit)
	}
}

// Page returns items[offset:offset+limit], clipped to items.
func Page[T any](items []T, offset, limit int) []T {
	if offset < 0 || limit <= 0 || offset >= len(items) {
		return nil
	}
	return items[offset:min(len(items), offset+limit)]
}

func genesisTime(state *spec.VersionedBeaconState) (uint64, error) {
	switch state.Version {
	case spec.DataVersionPhase0:
		if state.Phase0 != nil {
			return state.Phase0.GenesisTime, nil
		}
	case spec.DataVersionAltair:
		if state.Altair != nil {
			return state.Altair.GenesisTime, nil
		}
	case spec.DataVersionBellatrix:
		if state.Bellatrix != nil {
			return state.Bellatrix.GenesisTime, nil
		}
	case spec.DataVersionCapella:
		if state.Capella != nil {
			return state.Capella.GenesisTime, nil
		}
	case spec.DataVersionDeneb:
		if state.Deneb != nil {
			return state.Deneb.GenesisTime, nil
		}
	case spec.DataVersionElectra:
		if state.Electra != nil {
			return state.Electra.GenesisTime, nil
		}
	case spec.DataVersionFulu:
		if state.Fulu != nil {
			return state.Fulu.GenesisTime, nil
		}
	case spec.DataVersionGloas:
		if state.Gloas != nil {
			return state.Gloas.GenesisTime, nil
		}
	default:
		return 0, fmt.Errorf("unsupported state version %s", state.Version)
	}
	return 0, fmt.Errorf("no %s state", state.Version)
}

// SlotsBehind is how many slots the indexed state trails the wall clock at
// now: 0 at or ahead of it. It is 0 if SlotDuration isn't set.
func (x *Index) SlotsBehind(now time.Time) uint64 {
	if x.SlotDuration <= 0 || now.Before(x.GenesisTime) {
		return 0
	}
	wall := uint64(now.Sub(x.GenesisTime) / x.SlotDuration) //nolint:gosec // now is after genesis
	if wall <= uint64(x.Slot) {
		return 0
	}
	return wall - uint64(x.Slot)
}

// ValidatorCount is the number of validators in the indexed state.
func (x *Index) ValidatorCount() int { return len(x.validators) }
