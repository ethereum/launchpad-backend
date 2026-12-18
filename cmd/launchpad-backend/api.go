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
)

func runAPI(ctx context.Context, log *slog.Logger, cfg apiConfig) error {
	headers, err := cfg.beaconHeaders()
	if err != nil {
		return err
	}
	client, err := dialBeacon(ctx, cfg.BeaconURL, headers, cfg.StateTimeout)
	if err != nil {
		return err
	}
	bc, ok := client.(beacon.Client)
	if !ok {
		return errors.New("beacon client does not support states, events and spec")
	}
	indexer := beacon.NewIndexer(bc, cfg.StateTimeout, log.With("component", "beacon"))

	handler, err := api.NewHandler(api.NewServer(), indexer, log.With("component", "api"))
	if err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return indexer.Run(ctx) })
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
// request.
func dialBeacon(ctx context.Context, url string, headers map[string]string, timeout time.Duration) (eth2client.Service, error) {
	client, err := eth2http.New(ctx,
		eth2http.WithAddress(url),
		eth2http.WithExtraHeaders(headers),
		// The head event stream doesn't use this client, so it still follows
		// redirects to other hosts with the headers: see Remaining work in
		// DESIGN.md.
		eth2http.WithHTTPClient(newHTTPClient(timeout)),
		eth2http.WithTimeout(timeout),
		eth2http.WithLogLevel(zerolog.WarnLevel),
	)
	if err != nil {
		return nil, fmt.Errorf("connect to beacon node: %w", err)
	}
	return client, nil
}
