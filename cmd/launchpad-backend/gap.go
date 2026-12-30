package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/ethereum/launchpad-backend/internal/beacon"
	"github.com/ethereum/launchpad-backend/internal/execution"
	"github.com/ethereum/launchpad-backend/internal/gap"
	"github.com/ethereum/launchpad-backend/internal/network"
)

// gapRetry is how long runGap waits before asking an unreachable execution
// node again.
const gapRetry = 5 * time.Second

// gapHolder is the api's GapSource. It has no snapshot until runGap has
// started the gap.
type gapHolder struct{ g atomic.Pointer[gap.Gap] }

func (h *gapHolder) Current() *gap.Snapshot {
	if g := h.g.Load(); g != nil {
		return g.Current()
	}
	return nil
}

// misconfiguredError marks a startup check that retrying won't fix.
type misconfiguredError struct{ err error }

func (e *misconfiguredError) Error() string { return e.err.Error() }
func (e *misconfiguredError) Unwrap() error { return e.err }

// runGap waits until watchChain has read the network and the execution
// node answers, checks that the execution node is on the same chain, then
// runs the deposit gap until ctx is cancelled. Until then the deposits
// endpoint answers 503. It fails only on a misconfiguration.
func runGap(ctx context.Context, log *slog.Logger, cfg apiConfig, chain *chainHolder, el *execution.RPC,
	indexer *beacon.Indexer, holder *gapHolder, reg prometheus.Registerer,
) error {
	params, ok := chain.wait(ctx)
	if !ok {
		return nil
	}
	for {
		err := checkExecutionChain(ctx, params, el)
		if err == nil {
			break
		}
		if _, ok := errors.AsType[*misconfiguredError](err); ok {
			return err
		}
		log.Warn("can't read the execution node's chain ID yet; validator/{pubkeys}/deposits returns 503 until it can", "err", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(gapRetry):
		}
	}
	g := gap.New(el, indexer, gap.Config{
		Contract:  params.DepositContract,
		MaxBlocks: cfg.MaxGapBlocks,
		Poll:      cfg.ExecutionPoll,
		MaxAge:    cfg.MaxGapAge,
	}, log)
	if err := registerAll(reg, g.Collectors()); err != nil {
		return err
	}
	holder.g.Store(g)
	return g.Run(ctx)
}

// checkExecutionChain checks the execution node's chain ID against the
// network the beacon node reported.
func checkExecutionChain(ctx context.Context, params network.Params, el *execution.RPC) error {
	ctx, cancel := context.WithTimeout(ctx, beaconTimeout)
	defer cancel()
	id, err := el.ChainID(ctx)
	if err != nil {
		return err
	}
	if id != params.ChainID {
		return &misconfiguredError{fmt.Errorf("execution node is on chain %d, beacon node on chain %d", id, params.ChainID)}
	}
	return nil
}
