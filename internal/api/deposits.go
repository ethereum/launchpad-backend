package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"

	"github.com/ethereum/launchpad-backend/internal/store"
)

// Deposits reads the Postgres deposit index. *store.Store implements it.
type Deposits interface {
	// CheckSchema returns nil if the database is at this binary's schema.
	CheckSchema(ctx context.Context) error
	// Cursor returns how far the index has been built, or nil before the
	// first range.
	Cursor(ctx context.Context) (*store.Cursor, error)
	// DepositsBySender returns one page of a sender's pubkeys in
	// first-deposit order.
	DepositsBySender(ctx context.Context, from [20]byte, limit, offset int) ([]store.SenderDeposit, error)
}

// DepositChain is the chain and deposit contract the api serves. The deposit
// index must be for the same ones.
type DepositChain struct {
	ChainID  uint64
	Contract [20]byte
}

// ChainSource reports the api's DepositChain once it is known, e.g. after
// the beacon node has answered.
type ChainSource interface {
	DepositChain() (DepositChain, bool)
}

// depositQueryTimeout bounds one request's deposit index queries, so an
// unreachable database answers 503 promptly instead of hanging.
const depositQueryTimeout = 5 * time.Second

// unavailableError makes the response error handler answer 503 with msg.
// err, if set, is the cause, which is logged but not sent.
type unavailableError struct {
	msg string
	err error
}

func (e *unavailableError) Error() string {
	if e.err == nil {
		return e.msg
	}
	return e.msg + ": " + e.err.Error()
}

func (e *unavailableError) Unwrap() error { return e.err }

// GetValidatorsByDepositor returns one page of the pubkeys an address
// deposited for, in first-deposit order, with each one's validator index
// from the beacon index (null if the beacon chain hasn't processed it yet).
// It answers 503 unless the deposit index is at this binary's schema and
// its cursor is within maxDepositLag of now: a stale index would silently
// leave out recent deposits.
func (s *Server) GetValidatorsByDepositor(ctx context.Context, req GetValidatorsByDepositorRequestObject) (GetValidatorsByDepositorResponseObject, error) {
	var from [20]byte
	if !decodeHex(from[:], req.Eth1address) {
		// The spec pattern admits only 20-byte addresses.
		return nil, fmt.Errorf("unexpected address parameter length %d", len(req.Eth1address))
	}
	limit, offset := page(req.Params.Limit, req.Params.Offset)

	ctx, cancel := context.WithTimeout(ctx, depositQueryTimeout)
	defer cancel()
	if err := s.depositsReady(ctx); err != nil {
		return nil, err
	}
	rows, err := s.deposits.DepositsBySender(ctx, from, limit, offset)
	if err != nil {
		return nil, &unavailableError{msg: "deposit index unavailable", err: err}
	}

	// Only now: requests can queue for a database connection, and shouldn't
	// each keep an old index in memory meanwhile.
	idx, err := indexFrom(ctx)
	if err != nil {
		return nil, err
	}
	data := make([]ValidatorRef, 0, len(rows))
	for _, r := range rows {
		ref := ValidatorRef{Publickey: hexString(r.Pubkey[:]), ValidSignature: r.ValidSignature}
		if vi, ok := idx.ValidatorIndex(phase0.BLSPubKey(r.Pubkey)); ok {
			v := clampInt64(uint64(vi))
			ref.Validatorindex = &v
		}
		data = append(data, ref)
	}
	return GetValidatorsByDepositor200JSONResponse{
		Status: GetValidatorsByDepositor200JSONResponseBodyStatusOK,
		Data:   data,
	}, nil
}

// depositsReady returns an unavailableError unless the deposit index can be
// served: reachable, at this binary's schema, for the api's chain and deposit
// contract, and fresh. The cursor is read on every request, so a database
// that is swapped while the api runs is caught too.
func (s *Server) depositsReady(ctx context.Context) error {
	if err := s.deposits.CheckSchema(ctx); err != nil {
		if errors.Is(err, store.ErrSchemaMismatch) {
			return &unavailableError{msg: "deposit index schema not ready", err: err}
		}
		return &unavailableError{msg: "deposit index unavailable", err: err}
	}
	cur, err := s.deposits.Cursor(ctx)
	if err != nil {
		return &unavailableError{msg: "deposit index unavailable", err: err}
	}
	if cur == nil {
		return &unavailableError{msg: "deposit index not built yet"}
	}
	want, ok := s.chain.DepositChain()
	if !ok {
		return &unavailableError{msg: "deposit index network not known yet"}
	}
	if cur.ChainID != want.ChainID || cur.Contract != want.Contract {
		return &unavailableError{
			msg: "deposit index is for another chain or contract",
			err: fmt.Errorf("index is for chain %d, contract %#x; beacon node is on chain %d, contract %#x",
				cur.ChainID, cur.Contract, want.ChainID, want.Contract),
		}
	}
	blockTime := time.Unix(clampInt64(cur.BlockTime), 0)
	if lag := s.now().Sub(blockTime); lag > s.maxDepositLag {
		return &unavailableError{msg: fmt.Sprintf("deposit index is %s behind", lag.Round(time.Second))}
	}
	return nil
}
