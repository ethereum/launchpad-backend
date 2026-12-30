package api

import (
	"context"
	"fmt"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"

	"github.com/ethereum/launchpad-backend/internal/gap"
)

// GapSource provides the latest deposit gap. *gap.Gap implements it.
type GapSource interface {
	// Current returns the latest Snapshot, or nil if there is none yet.
	Current() *gap.Snapshot
}

// GetValidatorDeposits returns one item per requested pubkey that has been
// deposited, in request order, deduplicated. It reads one gap snapshot,
// and the beacon index inside it, so the state and the gap belong
// together.
//
// It answers 503 unless every execution block up to a recent execution
// head has been checked: an omitted pubkey tells the user it was never
// deposited, and a wrong answer could make them deposit it twice.
func (s *Server) GetValidatorDeposits(_ context.Context, req GetValidatorDepositsRequestObject) (GetValidatorDepositsResponseObject, error) {
	snap, err := s.gapReady()
	if err != nil {
		return nil, err
	}
	seen := make(map[phase0.BLSPubKey]struct{}, len(req.Pubkey))
	data := make([]Deposit, 0, len(req.Pubkey))
	for _, item := range req.Pubkey {
		var pk phase0.BLSPubKey
		if !decodeHex(pk[:], item) {
			// The spec pattern admits only 48-byte pubkeys.
			return nil, fmt.Errorf("unexpected pubkey parameter length %d", len(item))
		}
		if _, dup := seen[pk]; dup {
			continue
		}
		seen[pk] = struct{}{}
		if snap.Deposited(pk) {
			data = append(data, Deposit{Publickey: hexString(pk[:])})
		}
	}
	return GetValidatorDeposits200JSONResponse{
		Status: GetValidatorDeposits200JSONResponseBodyStatusOK,
		Data:   data,
	}, nil
}

// gapReady returns the current gap snapshot, or an unavailableError unless
// it can say a pubkey was never deposited: it reaches the index's coverage
// hash, its execution head is within maxGapAge of now, and the index is
// not optimistic.
func (s *Server) gapReady() (*gap.Snapshot, error) {
	snap := s.gap.Current()
	if snap == nil {
		return nil, &unavailableError{msg: "deposit gap not ready"}
	}
	// Age first: a snapshot that is too old may be invalid only because it
	// expired. Valid before Index, which an expired one doesn't have.
	if age := s.now().Sub(snap.HeadTime()); age > s.maxGapAge {
		return nil, &unavailableError{msg: fmt.Sprintf("execution head is %s old", age.Round(time.Second))}
	}
	if !snap.Valid {
		return nil, &unavailableError{msg: "execution chain does not reach the beacon state"}
	}
	if snap.Index.Optimistic {
		return nil, &unavailableError{msg: "beacon index is optimistic"}
	}
	return snap, nil
}
