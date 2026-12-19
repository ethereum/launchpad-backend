package beacon

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	eth2client "github.com/attestantio/go-eth2-client"
	"github.com/attestantio/go-eth2-client/api"
	apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/phase0"
)

// Client is the subset of a beacon node client the Indexer needs.
type Client interface {
	eth2client.BeaconStateProvider
	eth2client.EventsProvider
	eth2client.SpecProvider
}

// Indexer follows the beacon chain head and keeps an Index of the latest state.
type Indexer struct {
	client       Client
	fetchTimeout time.Duration
	log          *slog.Logger

	current atomic.Pointer[Index]

	// slotsPerEpoch is SLOTS_PER_EPOCH, read from the beacon node by Run
	// before it indexes anything. Only Run's goroutine uses it.
	slotsPerEpoch uint64

	// latestHead is the most recent head event not yet indexed.
	latestHead atomic.Pointer[apiv1.HeadEvent]
	// wake has capacity 1. A send that would block is dropped, because a
	// wake-up is already pending and will pick up latestHead.
	wake chan struct{}
}

// NewIndexer returns an Indexer that reads states from client. Each state
// fetch is cancelled after fetchTimeout.
func NewIndexer(client Client, fetchTimeout time.Duration, log *slog.Logger) *Indexer {
	return &Indexer{
		client:       client,
		fetchTimeout: fetchTimeout,
		log:          log,
		wake:         make(chan struct{}, 1),
	}
}

// Current returns the latest Index, or nil if no state has been indexed yet.
func (i *Indexer) Current() *Index {
	return i.current.Load()
}

// Run reads the chain spec, indexes the current head state, then re-indexes
// on every head event until ctx is cancelled. Heads that arrive while a state
// is being fetched are coalesced: only the newest one is indexed next.
//
// Run returns an error if it can't read SLOTS_PER_EPOCH from the spec. A
// failed state fetch or build is logged and the previous Index stays in place.
func (i *Indexer) Run(ctx context.Context) error {
	spe, err := i.readSlotsPerEpoch(ctx)
	if err != nil {
		return err
	}
	i.slotsPerEpoch = spe

	if err := i.client.Events(ctx, &api.EventsOpts{
		Topics: []string{"head"},
		HeadHandler: func(_ context.Context, ev *apiv1.HeadEvent) {
			i.latestHead.Store(ev)
			i.notify()
		},
	}); err != nil {
		return fmt.Errorf("subscribe to head events: %w", err)
	}

	// Index the current head right away rather than waiting for the next slot.
	i.notify()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-i.wake:
			i.update(ctx)
		}
	}
}

// readSlotsPerEpoch reads SLOTS_PER_EPOCH from the beacon node's
// /eth/v1/config/spec.
func (i *Indexer) readSlotsPerEpoch(ctx context.Context) (uint64, error) {
	specCtx, cancel := context.WithTimeout(ctx, i.fetchTimeout)
	defer cancel()
	resp, err := i.client.Spec(specCtx, &api.SpecOpts{})
	if err != nil {
		return 0, fmt.Errorf("read beacon spec: %w", err)
	}
	spe, ok := resp.Data["SLOTS_PER_EPOCH"].(uint64)
	if !ok || spe == 0 {
		return 0, fmt.Errorf("beacon spec has no usable SLOTS_PER_EPOCH (got %v)", resp.Data["SLOTS_PER_EPOCH"])
	}
	i.log.Info("read beacon spec", "slots_per_epoch", spe)
	return spe, nil
}

func (i *Indexer) notify() {
	select {
	case i.wake <- struct{}{}:
	default:
	}
}

func (i *Indexer) update(ctx context.Context) {
	cur := i.current.Load()
	stateID := "head"
	var stateRoot phase0.Root
	if ev := i.latestHead.Swap(nil); ev != nil {
		stateRoot = ev.State
		stateID = stateRoot.String()
		if cur != nil && cur.StateRoot == stateRoot {
			return
		}
	} else if cur != nil {
		// A head that arrived during the previous update was already
		// picked up by it, leaving a wake-up with nothing new to index.
		// "head" is only fetched by name at startup.
		return
	}

	start := time.Now()
	fetchCtx, cancel := context.WithTimeout(ctx, i.fetchTimeout)
	defer cancel()
	resp, err := i.client.BeaconState(fetchCtx, &api.BeaconStateOpts{State: stateID})
	if err != nil {
		if ctx.Err() == nil {
			i.log.Error("fetch beacon state", "state", stateID, "err", err)
		}
		return
	}
	fetched := time.Since(start)

	idx, err := BuildIndex(resp.Data, stateRoot, i.slotsPerEpoch)
	if err != nil {
		i.log.Error("build beacon index", "state", stateID, "err", err)
		return
	}
	i.current.Store(idx)
	i.log.Info("indexed beacon state",
		"slot", idx.Slot,
		"state", stateID,
		"fetch", fetched.Round(time.Millisecond),
		"total", time.Since(start).Round(time.Millisecond))
}
