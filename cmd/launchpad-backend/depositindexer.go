package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ethereum/launchpad-backend/internal/depositindexer"
	"github.com/ethereum/launchpad-backend/internal/execution"
	"github.com/ethereum/launchpad-backend/internal/network"
	"github.com/ethereum/launchpad-backend/internal/store"
)

// beaconTimeout bounds the indexer's startup reads from the beacon node.
const beaconTimeout = 30 * time.Second

func runDepositIndexer(ctx context.Context, log *slog.Logger, cfg depositIndexerConfig) error {
	var chain *network.Chain
	if cfg.BeaconURL != "" {
		c, err := beaconChain(ctx, cfg)
		if err != nil {
			return err
		}
		chain = &c
	}
	params, err := network.Resolve(cfg.Network, network.Overrides{
		ChainID:            cfg.ChainID,
		DepositContract:    cfg.DepositContract,
		StartBlock:         cfg.StartBlock,
		GenesisForkVersion: cfg.GenesisForkVersion,
	}, chain)
	if err != nil {
		return err
	}
	headers, err := parseHeaders("execution-header", cfg.ExecutionHeaders)
	if err != nil {
		return err
	}

	st, err := store.Open(ctx, cfg.DatabaseURL, cfg.DatabaseMaxConns)
	if err != nil {
		return err
	}
	defer st.Close()
	if err := st.Migrate(ctx, log.With("component", "migrate")); err != nil {
		return err
	}

	el, err := execution.DialRPC(ctx, cfg.ExecutionURL, headers, newHTTPClient(30*time.Second), cfg.ExecutionTimeout)
	if err != nil {
		return err
	}
	defer el.Close()

	// Metrics are served from here on, so a standby waiting for the lock
	// reports its process metrics too.
	reg := newRegistry()
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error { return serveMetrics(gctx, cfg.MetricsListen, reg, cfg.Pprof, log) })
	g.Go(func() error {
		log.Info("waiting for the indexer lock")
		w, err := st.LockIndexer(gctx, cfg.SessionTimeout)
		if err != nil {
			return err
		}
		defer w.Release()

		log.Info("indexing deposits", "network", params.Name, "chain_id", params.ChainID,
			"contract", fmt.Sprintf("%#x", params.DepositContract), "start_block", params.StartBlock,
			"checked_against_beacon", chain != nil)
		indexer := depositindexer.New(el, w, depositindexer.Config{
			Network:       params,
			Confirmations: cfg.Confirmations,
			Rewind:        cfg.Rewind,
			LogRange:      cfg.LogRange,
			PollInterval:  cfg.PollInterval,
		}, log.With("component", "deposits"))
		if err := registerAll(reg, indexer.Collectors()); err != nil {
			return err
		}

		// If the session holding the lock is lost, stop: another indexer
		// may hold the lock now. A restart waits for it again.
		ig, igctx := errgroup.WithContext(gctx)
		ig.Go(func() error { return w.KeepAlive(igctx, cfg.SessionTimeout/4) })
		ig.Go(func() error {
			if err := indexer.Run(igctx); err != nil {
				return err
			}
			// Run returns nil only once igctx is done: if KeepAlive
			// failed, its error is the one ig.Wait reports.
			return igctx.Err()
		})
		return ig.Wait()
	})
	err = g.Wait()
	if ctx.Err() != nil {
		return nil // shutting down
	}
	return err
}

// beaconChain reads the network's parameters from the beacon node.
func beaconChain(ctx context.Context, cfg depositIndexerConfig) (network.Chain, error) {
	headers, err := parseHeaders("beacon-header", cfg.BeaconHeaders)
	if err != nil {
		return network.Chain{}, err
	}
	// Stop the client's background work once the reads are done.
	ctx, cancel := context.WithTimeout(ctx, beaconTimeout)
	defer cancel()
	client, err := dialBeacon(ctx, cfg.BeaconURL, headers, beaconTimeout, false)
	if err != nil {
		return network.Chain{}, err
	}
	b, ok := client.(network.Beacon)
	if !ok {
		return network.Chain{}, errors.New("beacon client does not support deposit contract and genesis")
	}
	return network.FromBeacon(ctx, b)
}
