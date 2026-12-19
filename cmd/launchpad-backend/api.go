package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	eth2client "github.com/attestantio/go-eth2-client"
	eth2http "github.com/attestantio/go-eth2-client/http"
	"github.com/rs/zerolog"
	"golang.org/x/sync/errgroup"

	"github.com/ethereum/launchpad-backend/internal/api"
	"github.com/ethereum/launchpad-backend/internal/beacon"
	"github.com/ethereum/launchpad-backend/internal/execution"
	"github.com/ethereum/launchpad-backend/internal/network"
	"github.com/ethereum/launchpad-backend/internal/store"
)

func runAPI(ctx context.Context, log *slog.Logger, cfg apiConfig) error {
	headers, err := cfg.beaconHeaders()
	if err != nil {
		return err
	}
	// The beacon node may be down at startup: the indexer retries, and the
	// API stays not ready until it has a state.
	client, err := dialBeacon(ctx, cfg.BeaconURL, headers, cfg.StateTimeout, true)
	if err != nil {
		return err
	}
	bc, ok := client.(beacon.Client)
	if !ok {
		return errors.New("beacon client does not support states, events and spec")
	}
	nb, ok := client.(network.Beacon)
	if !ok {
		return errors.New("beacon client does not support deposit contract and genesis")
	}
	indexer := beacon.NewIndexer(bc, cfg.StateTimeout, log.With("component", "beacon"))

	// Postgres serves only validator/eth1/{address}: start, and serve the
	// rest, even while it is unreachable.
	st, err := store.New(cfg.DatabaseURL, cfg.DatabaseMaxConns)
	if err != nil {
		return err
	}
	defer st.Close()
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	if err := st.CheckSchema(checkCtx); err != nil {
		log.Warn("deposit index not available yet; validator/eth1/{address} returns 503 until it is", "err", err)
	}
	cancel()

	// Both deposit endpoints must be for the beacon node's chain and contract.
	chain := newChainHolder()

	execHeaders, err := parseHeaders("execution-header", cfg.ExecutionHeaders)
	if err != nil {
		return err
	}
	// No per-call timeout: each gap refresh has its own deadline.
	el, err := execution.DialRPC(ctx, cfg.ExecutionURL, execHeaders, newHTTPClient(30*time.Second), 0)
	if err != nil {
		return err
	}
	defer el.Close()
	gaps := &gapHolder{}

	handler, err := api.NewHandler(api.NewServer(api.Config{
		Deposits:      st,
		Chain:         chain,
		MaxDepositLag: cfg.MaxDepositLag,
		Gap:           gaps,
		MaxGapAge:     cfg.MaxGapAge,
	}), indexer, log.With("component", "api"))
	if err != nil {
		return err
	}

	reg := newRegistry()
	httpMetrics, err := api.NewHTTPMetrics(reg)
	if err != nil {
		return err
	}
	reg.MustRegister(indexer.Collectors()...)
	reg.MustRegister(api.DepositIndexAge(st))
	// The health endpoints aren't in the spec, so they sit beside the
	// spec-validated API router rather than in it.
	mux := http.NewServeMux()
	health := api.Health(indexer, cfg.MaxIndexLag)
	mux.Handle("GET /healthz", health)
	mux.Handle("GET /readyz", health)
	mux.Handle("/", handler)
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           httpMetrics.Middleware(api.CORS(cfg.CORSOrigins)(mux)),
		ReadHeaderTimeout: 10 * time.Second,
	}

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return indexer.Run(ctx) })
	g.Go(func() error {
		return watchChain(ctx, log.With("component", "chain"), nb, cfg.Network, chain, 5*time.Second)
	})
	g.Go(func() error { return runGap(ctx, log.With("component", "gap"), cfg, chain, el, indexer, gaps, reg) })
	g.Go(func() error { return serveMetrics(ctx, cfg.MetricsListen, reg, cfg.Pprof, log) })
	g.Go(func() error {
		log.Info("listening", "addr", cfg.Listen)
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	})
	g.Go(func() error {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	})
	return g.Wait()
}

// dialBeacon connects to a beacon node's REST API. timeout bounds each
// request. With delayedStart, it succeeds even if the node is unreachable,
// and requests fail until the node is up.
func dialBeacon(ctx context.Context, url string, headers map[string]string, timeout time.Duration, delayedStart bool) (eth2client.Service, error) {
	client, err := eth2http.New(ctx,
		eth2http.WithAddress(url),
		eth2http.WithExtraHeaders(headers),
		// The head event stream doesn't use this client, so it still follows
		// redirects to other hosts with the headers: see Remaining work in
		// DESIGN.md.
		eth2http.WithHTTPClient(newHTTPClient(timeout)),
		eth2http.WithTimeout(timeout),
		eth2http.WithLogLevel(zerolog.WarnLevel),
		eth2http.WithAllowDelayedStart(delayedStart),
	)
	if err != nil {
		return nil, fmt.Errorf("connect to beacon node: %w", err)
	}
	return client, nil
}
