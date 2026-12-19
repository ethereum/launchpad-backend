package main

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/ethereum/launchpad-backend/internal/api"
	"github.com/ethereum/launchpad-backend/internal/network"
)

// chainHolder is an api.ChainSource that watchChain fills in.
type chainHolder struct {
	p atomic.Pointer[api.DepositChain]
}

func (h *chainHolder) DepositChain() (api.DepositChain, bool) {
	c := h.p.Load()
	if c == nil {
		return api.DepositChain{}, false
	}
	return *c, true
}

// watchChain reads the chain ID and deposit contract from the beacon node
// into h, retrying every retry until the node answers or ctx ends, so the
// api starts without a reachable beacon node.
func watchChain(ctx context.Context, log *slog.Logger, b network.Beacon, h *chainHolder, retry time.Duration) error {
	for {
		readCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		c, err := network.FromBeacon(readCtx, b)
		cancel()
		if err == nil {
			h.p.Store(&api.DepositChain{ChainID: c.ChainID, Contract: c.DepositContract})
			log.Info("serving deposits", "chain_id", c.ChainID, "contract", fmt.Sprintf("%#x", c.DepositContract))
			return nil
		}
		log.Warn("can't read the deposit contract from the beacon node yet; validator/eth1/{address} returns 503 until it can", "err", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(retry):
		}
	}
}
