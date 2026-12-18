package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/launchpad-backend/internal/api"
	"github.com/ethereum/launchpad-backend/internal/network"
)

// chainHolder holds the api's network once watchChain has read it. It is
// the api's ChainSource, and runGap waits on it.
type chainHolder struct {
	p     atomic.Pointer[network.Params]
	once  sync.Once
	ready chan struct{}
}

func newChainHolder() *chainHolder { return &chainHolder{ready: make(chan struct{})} }

func (h *chainHolder) set(p network.Params) {
	h.p.Store(&p)
	h.once.Do(func() { close(h.ready) })
}

// DepositChain implements api.ChainSource.
func (h *chainHolder) DepositChain() (api.DepositChain, bool) {
	p := h.p.Load()
	if p == nil {
		return api.DepositChain{}, false
	}
	return api.DepositChain{ChainID: p.ChainID, Contract: p.DepositContract}, true
}

// wait returns the network once it is known, or false if ctx ends first.
func (h *chainHolder) wait(ctx context.Context) (network.Params, bool) {
	select {
	case <-h.ready:
		return *h.p.Load(), true
	case <-ctx.Done():
		return network.Params{}, false
	}
}

// watchChain reads the network from the beacon node into h, retrying every
// retry until the node answers or ctx ends, so the api starts without a
// reachable beacon node. name, if set, is the network the beacon node must
// be on. It fails only if the beacon node's network doesn't match.
func watchChain(ctx context.Context, log *slog.Logger, b network.Beacon, name string, h *chainHolder, retry time.Duration) error {
	for {
		readCtx, cancel := context.WithTimeout(ctx, beaconTimeout)
		chain, err := network.FromBeacon(readCtx, b)
		cancel()
		if err == nil {
			params, err := network.Resolve(name, network.Overrides{}, &chain)
			if err != nil {
				return err
			}
			h.set(params)
			log.Info("serving deposits", "network", params.Name, "chain_id", params.ChainID,
				"contract", fmt.Sprintf("%#x", params.DepositContract))
			return nil
		}
		log.Warn("can't read the network from the beacon node yet; the deposit endpoints return 503 until it can", "err", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retry):
		}
	}
}
