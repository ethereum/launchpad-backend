// Command launchpad-backend serves the Staking Launchpad's beaconcha.in-compatible API.
//
// Subcommands:
//
//	api              serve the HTTP API, indexing beacon state in memory
//	deposit-indexer  index deposit contract logs into Postgres (not implemented yet)
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	eth2http "github.com/attestantio/go-eth2-client/http"
	"github.com/rs/zerolog"
	"golang.org/x/sync/errgroup"

	"launchpad-backend/internal/api"
	"launchpad-backend/internal/beacon"
)

func usage() {
	fmt.Fprintf(os.Stderr, `Usage: %s <command> [flags]

Commands:
  api              serve the HTTP API, indexing beacon state in memory
  deposit-indexer  index deposit contract logs into Postgres

Run '%s <command> -h' for a command's flags.
`, os.Args[0], os.Args[0])
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "api":
		err = runAPI(ctx, log, args)
	case "deposit-indexer":
		err = runDepositIndexer(ctx, log, args)
	case "-h", "-help", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		usage()
		os.Exit(2)
	}
	if err != nil {
		log.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func runAPI(ctx context.Context, log *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("api", flag.ExitOnError)
	listen := fs.String("listen", ":8080", "HTTP listen address")
	beaconURL := fs.String("beacon-url", "http://localhost:5052", "beacon node REST API URL")
	stateTimeout := fs.Duration("state-timeout", 2*time.Minute, "timeout for fetching one beacon state")
	_ = fs.Parse(args)

	client, err := eth2http.New(ctx,
		eth2http.WithAddress(*beaconURL),
		eth2http.WithTimeout(*stateTimeout),
		eth2http.WithLogLevel(zerolog.WarnLevel),
	)
	if err != nil {
		return fmt.Errorf("connect to beacon node: %w", err)
	}
	bc, ok := client.(beacon.Client)
	if !ok {
		return errors.New("beacon client does not support states and events")
	}
	indexer := beacon.NewIndexer(bc, *stateTimeout, log.With("component", "beacon"))

	srv := &http.Server{
		Addr:              *listen,
		Handler:           api.NewHandler(api.NewServer(indexer), log.With("component", "api")),
		ReadHeaderTimeout: 10 * time.Second,
	}

	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() error { return indexer.Run(ctx) })
	g.Go(func() error {
		log.Info("listening", "addr", *listen)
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

func runDepositIndexer(_ context.Context, _ *slog.Logger, args []string) error {
	fs := flag.NewFlagSet("deposit-indexer", flag.ExitOnError)
	_ = fs.Parse(args)
	return errors.New("deposit-indexer is not implemented yet")
}
