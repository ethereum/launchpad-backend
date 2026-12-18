// Command launchpad-backend serves the Staking Launchpad's beaconcha.in-compatible API.
//
// Subcommands:
//
//	api              serve the HTTP API, indexing beacon state in memory
//	deposit-indexer  index deposit contract logs into Postgres
//	version          print the version
//
// Every setting can be given, highest priority first, as a command-line
// flag (--beacon-url), an environment variable (LAUNCHPAD_BEACON_URL), a key
// in the YAML file named by --config (beacon-url), or left at its default.
// See config.example.yaml.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

// version is set at build time with -ldflags "-X main.version=v1.2.3".
var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := newRootCmd(runAPI, runDepositIndexer).ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
