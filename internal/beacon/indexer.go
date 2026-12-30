package beacon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	eth2client "github.com/attestantio/go-eth2-client"
	"github.com/attestantio/go-eth2-client/api"
	apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
)

// Client is the subset of a beacon node client the Indexer needs.
type Client interface {
	eth2client.BeaconBlockHeadersProvider
	eth2client.BeaconStateProvider
	eth2client.EventsProvider
	eth2client.SpecProvider
}

// Indexer follows the beacon chain head and keeps an Index of the latest state.
type Indexer struct {
	client       Client
	fetchTimeout time.Duration
	log          *slog.Logger
	metrics      indexerMetrics

	current atomic.Pointer[Index]
	// changed is closed when the next Index is published. Guarded by mu;
	// nil until someone asks for it.
	mu      sync.Mutex
	changed chan struct{}

	// slotsPerEpoch and slotDuration are read from the beacon node's spec
	// by Run before it indexes anything. Only Run's goroutine uses them.
	slotsPerEpoch uint64
	slotDuration  time.Duration

	// unsubscribe ends the current head event subscription. Only Run's
	// goroutine uses it.
	unsubscribe context.CancelFunc
	// lastEvent is when the last head event arrived, or the subscription
	// started, in Unix nanoseconds.
	lastEvent atomic.Int64

	// latestHead is the most recent head event not yet indexed.
	latestHead atomic.Pointer[apiv1.HeadEvent]
	// headsHandled counts the head events update has finished with,
	// whatever the outcome. Tests wait on it instead of sleeping.
	headsHandled atomic.Uint64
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
		metrics:      newIndexerMetrics(),
		wake:         make(chan struct{}, 1),
	}
}

// Current returns the latest Index, or nil if no state has been indexed yet.
func (i *Indexer) Current() *Index {
	return i.current.Load()
}

// Changed returns a channel that is closed when the next Index is
// published. Ask for it before reading Current, so an Index published in
// between isn't missed.
func (i *Indexer) Changed() <-chan struct{} {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.changed == nil {
		i.changed = make(chan struct{})
	}
	return i.changed
}

// publish makes idx the current Index and wakes Changed's waiters.
func (i *Indexer) publish(idx *Index) {
	i.current.Store(idx)
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.changed != nil {
		close(i.changed)
		i.changed = nil
	}
}

// setupRetry is how long Run waits before trying an unreachable beacon
// node again.
var setupRetry = 5 * time.Second

// notFoundRetries are the waits before asking again for a state the beacon
// node answered 404 for. Lighthouse announces a head about 20 ms before it
// can serve that state.
var notFoundRetries = []time.Duration{
	50 * time.Millisecond, 100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond, time.Second,
}

// quietSlots is how many slots may pass without a head event before Run
// subscribes again. A few missed slots in a row are rare, and subscribing
// again after them does no harm.
const quietSlots = 3

// errBadSpec marks a spec that can't be used: retrying won't help.
var errBadSpec = errors.New("unusable beacon spec")

// Run reads the chain spec, indexes the current head state, then re-indexes
// on every head event until ctx is cancelled. Heads that arrive while a state
// is being fetched are coalesced: only the newest one is indexed next.
//
// If head events stop, Run subscribes again and reads the head itself: the
// connection may be to a node that went silent.
//
// While the beacon node can't be reached, Run keeps retrying, so the API
// starts without it and stays not ready. It returns an error if the spec
// lacks a usable SLOTS_PER_EPOCH or slot duration. A failed state fetch or
// build is logged and the previous Index stays in place.
func (i *Indexer) Run(ctx context.Context) error {
	for {
		err := i.setup(ctx)
		if err == nil {
			break
		}
		if errors.Is(err, errBadSpec) {
			return err
		}
		i.log.Warn("beacon node not available; retrying", "err", err, "in", setupRetry)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(setupRetry):
		}
	}

	// Index the current head right away rather than waiting for the next slot.
	i.update(ctx, true)

	tick := time.NewTicker(i.slotDuration)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-i.wake:
			i.update(ctx, false)
		case <-tick.C:
			quiet := time.Since(time.Unix(0, i.lastEvent.Load()))
			if quiet < quietSlots*i.slotDuration {
				continue
			}
			i.log.Warn("no head events; subscribing again", "quiet", quiet.Round(time.Millisecond))
			if err := i.subscribe(ctx); err != nil && ctx.Err() == nil {
				i.log.Warn("beacon node not available; retrying", "err", err)
			}
			i.update(ctx, true)
		}
	}
}

// setup reads the spec and subscribes to head events.
func (i *Indexer) setup(ctx context.Context) error {
	if err := i.readSpec(ctx); err != nil {
		return err
	}
	return i.subscribe(ctx)
}

// subscribe subscribes to head events, ending the previous subscription.
func (i *Indexer) subscribe(ctx context.Context) error {
	if i.unsubscribe != nil {
		i.unsubscribe()
	}
	ctx, i.unsubscribe = context.WithCancel(ctx)
	i.lastEvent.Store(time.Now().UnixNano())
	if err := i.client.Events(ctx, &api.EventsOpts{
		Topics: []string{"head"},
		HeadHandler: func(_ context.Context, ev *apiv1.HeadEvent) {
			if ctx.Err() != nil {
				return // a late event from a subscription that was replaced
			}
			i.lastEvent.Store(time.Now().UnixNano())
			i.latestHead.Store(ev)
			i.notify()
		},
	}); err != nil {
		return fmt.Errorf("subscribe to head events: %w", err)
	}
	return nil
}

// readSpec reads SLOTS_PER_EPOCH and the slot duration from the beacon
// node's /eth/v1/config/spec. The duration is SLOT_DURATION_MS, or
// SECONDS_PER_SLOT from nodes that predate it.
func (i *Indexer) readSpec(ctx context.Context) error {
	specCtx, cancel := context.WithTimeout(ctx, i.fetchTimeout)
	defer cancel()
	resp, err := i.client.Spec(specCtx, &api.SpecOpts{})
	if err != nil {
		return fmt.Errorf("read beacon spec: %w", err)
	}
	spe, ok := resp.Data["SLOTS_PER_EPOCH"].(uint64)
	if !ok || spe == 0 {
		return fmt.Errorf("%w: no usable SLOTS_PER_EPOCH (got %v)", errBadSpec, resp.Data["SLOTS_PER_EPOCH"])
	}
	var slot time.Duration
	if ms, ok := resp.Data["SLOT_DURATION_MS"].(uint64); ok && ms > 0 && ms < uint64(time.Hour/time.Millisecond) {
		slot = time.Duration(ms) * time.Millisecond
	} else if d, ok := resp.Data["SECONDS_PER_SLOT"].(time.Duration); ok && d > 0 {
		slot = d
	} else {
		return fmt.Errorf("%w: no usable SLOT_DURATION_MS or SECONDS_PER_SLOT", errBadSpec)
	}
	i.slotsPerEpoch, i.slotDuration = spe, slot
	i.log.Info("read beacon spec", "slots_per_epoch", spe, "slot_duration", slot)
	return nil
}

func (i *Indexer) notify() {
	select {
	case i.wake <- struct{}{}:
	default:
	}
}

// target is a state to index: its root and slot, and whether the beacon
// node called it optimistic.
type target struct {
	root       phase0.Root
	slot       phase0.Slot
	optimistic bool
}

// update indexes the newest head, if it isn't indexed already. If no head
// event is waiting and poll is set, it reads the head block's header and
// indexes that block's state, so every state is fetched by root and checked
// against its slot.
func (i *Indexer) update(ctx context.Context, poll bool) {
	cur := i.current.Load()
	var t target
	switch ev := i.latestHead.Swap(nil); {
	case ev != nil:
		defer i.headsHandled.Add(1)
		t = target{root: ev.State, slot: ev.Slot, optimistic: ev.ExecutionOptimistic}
	case !poll:
		// A head that arrived during the previous update was already
		// picked up by it, leaving a wake-up with nothing new to index.
		return
	default:
		var err error
		if t, err = i.headTarget(ctx); err != nil {
			if ctx.Err() == nil {
				i.metrics.failures.Inc()
				i.log.Error("read head block header", "err", err)
			}
			return
		}
		if cur != nil && t.slot < cur.Slot {
			return // the node that answered is behind
		}
	}

	if cur != nil && cur.StateRoot == t.root {
		// Same state, but the beacon node may have finished (or undone)
		// validating its execution payload. Publish a copy with the new
		// flag: a published Index is never changed, and the copy shares its
		// read-only contents.
		if cur.Optimistic != t.optimistic {
			next := *cur
			next.Optimistic = t.optimistic
			i.publish(&next)
			i.log.Info("beacon state optimistic status changed", "slot", next.Slot, "optimistic", t.optimistic)
		}
		return
	}

	stateID := t.root.String()
	start := time.Now()
	fetchCtx, cancel := context.WithTimeout(ctx, i.fetchTimeout)
	defer cancel()
	resp, err := i.fetchState(fetchCtx, stateID)
	if err == nil && (resp == nil || resp.Data == nil) {
		err = errors.New("beacon node returned no state")
	}
	if err != nil {
		if ctx.Err() == nil {
			i.metrics.failures.Inc()
			i.log.Error("fetch beacon state", "state", stateID, "err", err)
		}
		return
	}
	fetched := time.Since(start)
	i.metrics.seconds.WithLabelValues("fetch").Observe(fetched.Seconds())

	idx, err := BuildIndex(resp.Data, t.root, i.slotsPerEpoch)
	if err == nil && idx.Slot != t.slot {
		// Publishing it would record the wrong state under this root, and
		// a repeat of the root would then be skipped.
		err = fmt.Errorf("state is for slot %d, want slot %d", idx.Slot, t.slot)
	}
	if err != nil {
		i.metrics.failures.Inc()
		i.log.Error("build beacon index", "state", stateID, "err", err)
		return
	}
	i.metrics.seconds.WithLabelValues("build").Observe((time.Since(start) - fetched).Seconds())
	// Set before publishing: a published Index is never changed.
	idx.SlotDuration = i.slotDuration
	idx.Optimistic = t.optimistic || resp.Metadata["Eth-Execution-Optimistic"] == "true" || resp.Metadata["execution_optimistic"] == true
	i.publish(idx)
	i.log.Info("indexed beacon state",
		"slot", idx.Slot,
		"state", stateID,
		"coverage", fmt.Sprintf("%#x", idx.CoverageHash),
		"pending_deposits", len(idx.pendingDeposits),
		"fetch", fetched.Round(time.Millisecond),
		"total", time.Since(start).Round(time.Millisecond))
}

// fetchState fetches a state, asking again if the beacon node doesn't have
// it yet.
func (i *Indexer) fetchState(ctx context.Context, stateID string) (*api.Response[*spec.VersionedBeaconState], error) {
	for n := 0; ; n++ {
		resp, err := i.client.BeaconState(ctx, &api.BeaconStateOpts{State: stateID})
		var apiErr *api.Error
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound || n == len(notFoundRetries) {
			return resp, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(notFoundRetries[n]):
		}
	}
}

// headTarget reads the head block's header: its state root and slot, and
// whether the beacon node calls it optimistic.
func (i *Indexer) headTarget(ctx context.Context) (target, error) {
	ctx, cancel := context.WithTimeout(ctx, i.fetchTimeout)
	defer cancel()
	resp, err := i.client.BeaconBlockHeader(ctx, &api.BeaconBlockHeaderOpts{Block: "head"})
	if err != nil {
		return target{}, err
	}
	if resp == nil || resp.Data == nil || resp.Data.Header == nil || resp.Data.Header.Message == nil {
		return target{}, errors.New("beacon node returned no head header")
	}
	m := resp.Data.Header.Message
	return target{
		root:       m.StateRoot,
		slot:       m.Slot,
		optimistic: resp.Metadata["execution_optimistic"] == true,
	}, nil
}
