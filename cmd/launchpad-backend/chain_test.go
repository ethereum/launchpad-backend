package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	eth2api "github.com/attestantio/go-eth2-client/api"
	apiv1 "github.com/attestantio/go-eth2-client/api/v1"

	"github.com/ethereum/launchpad-backend/internal/api"
)

// flakyBeacon fails its first fails deposit contract reads.
type flakyBeacon struct {
	fails atomic.Int32
}

func (f *flakyBeacon) DepositContract(context.Context, *eth2api.DepositContractOpts) (*eth2api.Response[*apiv1.DepositContract], error) {
	if f.fails.Add(-1) >= 0 {
		return nil, errors.New("connection refused")
	}
	return &eth2api.Response[*apiv1.DepositContract]{Data: &apiv1.DepositContract{ChainID: 12345, Address: make([]byte, 20)}}, nil
}

func (f *flakyBeacon) Genesis(context.Context, *eth2api.GenesisOpts) (*eth2api.Response[*apiv1.Genesis], error) {
	return &eth2api.Response[*apiv1.Genesis]{Data: &apiv1.Genesis{}}, nil
}

func TestWatchChainRetries(t *testing.T) {
	b := &flakyBeacon{}
	b.fails.Store(2)
	h := newChainHolder()
	if _, ok := h.DepositChain(); ok {
		t.Fatal("chain known before the beacon node answered")
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := watchChain(context.Background(), log, b, "", h, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if c, ok := h.DepositChain(); !ok || c != (api.DepositChain{ChainID: 12345}) {
		t.Errorf("chain %+v, %v", c, ok)
	}
	if p, ok := h.wait(context.Background()); !ok || p.ChainID != 12345 {
		t.Errorf("wait: %+v, %v", p, ok)
	}
}

func TestWatchChainStopsWithContext(t *testing.T) {
	b := &flakyBeacon{}
	b.fails.Store(1 << 30)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	h := newChainHolder()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := watchChain(ctx, log, b, "", h, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.DepositChain(); ok {
		t.Error("chain known though the beacon node never answered")
	}
	if _, ok := h.wait(ctx); ok {
		t.Error("wait returned a chain")
	}
}

func TestWatchChainRefusesAnotherNetwork(t *testing.T) {
	h := newChainHolder()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := watchChain(context.Background(), log, &flakyBeacon{}, "hoodi", h, time.Millisecond); err == nil {
		t.Error("accepted a beacon node on another chain")
	}
	if _, ok := h.DepositChain(); ok {
		t.Error("published a chain that doesn't match the network")
	}
}
