package beacon

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/attestantio/go-eth2-client/api"
	apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/fulu"
	"github.com/attestantio/go-eth2-client/spec/phase0"
)

// fakeClient serves states whose slot is the first byte of the requested
// state root. The head block header names state root {headSlot}, at that
// slot (0 means 1).
type fakeClient struct {
	mu       sync.Mutex
	head     func(context.Context, *apiv1.HeadEvent)
	headSlot byte
	// subscriptions holds the context of each Events call.
	subscriptions []context.Context
	requested     []string
	release       chan struct{} // if non-nil, each fetch waits for a value
	fail          bool
	// spec is served by Spec. nil means SLOTS_PER_EPOCH 32 and 12s slots.
	spec map[string]any
	// specFailures is how many Spec calls fail, as if the node were down.
	specFailures int
	// optimistic marks the heads sendHead sends.
	optimistic bool
	// wrongSlot serves each state one slot later than its root says, and
	// noState serves no state at all.
	wrongSlot, noState bool
	// notFound is how many state fetches answer 404.
	notFound int
}

func (f *fakeClient) BeaconBlockHeader(_ context.Context, opts *api.BeaconBlockHeaderOpts) (*api.Response[*apiv1.BeaconBlockHeader], error) {
	if opts.Block != "head" {
		return nil, fmt.Errorf("unexpected block %q", opts.Block)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	slot := max(f.headSlot, 1)
	return &api.Response[*apiv1.BeaconBlockHeader]{Data: &apiv1.BeaconBlockHeader{
		Header: &phase0.SignedBeaconBlockHeader{Message: &phase0.BeaconBlockHeader{Slot: phase0.Slot(slot), StateRoot: phase0.Root{slot}}},
	}}, nil
}

func (f *fakeClient) Spec(context.Context, *api.SpecOpts) (*api.Response[map[string]any], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.specFailures > 0 {
		f.specFailures--
		return nil, errors.New("connection refused")
	}
	if f.spec == nil {
		return &api.Response[map[string]any]{Data: map[string]any{"SLOTS_PER_EPOCH": uint64(32), "SLOT_DURATION_MS": uint64(12000)}}, nil
	}
	return &api.Response[map[string]any]{Data: f.spec}, nil
}

func (f *fakeClient) Events(ctx context.Context, opts *api.EventsOpts) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.head = opts.HeadHandler
	f.subscriptions = append(f.subscriptions, ctx)
	return nil
}

func (f *fakeClient) BeaconState(ctx context.Context, opts *api.BeaconStateOpts) (*api.Response[*spec.VersionedBeaconState], error) {
	f.mu.Lock()
	f.requested = append(f.requested, opts.State)
	release, fail, wrongSlot, noState := f.release, f.fail, f.wrongSlot, f.noState
	notFound := f.notFound > 0
	if notFound {
		f.notFound--
	}
	f.mu.Unlock()
	if release != nil {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if fail {
		return nil, errors.New("boom")
	}
	if notFound {
		return nil, errors.Join(errors.New("fetch"), &api.Error{Method: http.MethodGet, StatusCode: http.StatusNotFound})
	}
	if noState {
		return &api.Response[*spec.VersionedBeaconState]{}, nil
	}
	root, err := hex.DecodeString(strings.TrimPrefix(opts.State, "0x"))
	if err != nil || len(root) != 32 {
		return nil, fmt.Errorf("bad state id %q", opts.State)
	}
	slot := phase0.Slot(root[0])
	if wrongSlot {
		slot++
	}
	return &api.Response[*spec.VersionedBeaconState]{Data: &spec.VersionedBeaconState{
		Version: spec.DataVersionFulu,
		Fulu:    &fulu.BeaconState{Slot: slot},
	}}, nil
}

func (f *fakeClient) sendHead(slot byte) {
	f.mu.Lock()
	h, optimistic := f.head, f.optimistic
	f.mu.Unlock()
	h(context.Background(), &apiv1.HeadEvent{Slot: phase0.Slot(slot), State: phase0.Root{slot}, ExecutionOptimistic: optimistic})
}

func (f *fakeClient) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.requested...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func start(t *testing.T, f *fakeClient) *Indexer {
	t.Helper()
	idx := NewIndexer(f, time.Second, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := idx.Run(ctx); err != nil {
			t.Errorf("Run: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	waitFor(t, "head subscription", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.head != nil
	})
	return idx
}

// sendAndWait sends a head and waits until the indexer has finished with
// it, whatever the outcome.
func sendAndWait(t *testing.T, idx *Indexer, f *fakeClient, slot byte) {
	t.Helper()
	n := idx.headsHandled.Load()
	f.sendHead(slot)
	waitFor(t, fmt.Sprintf("head %d handled", slot), func() bool { return idx.headsHandled.Load() > n })
}

func slotIs(idx *Indexer, slot phase0.Slot) func() bool {
	return func() bool { c := idx.Current(); return c != nil && c.Slot == slot }
}

func TestIndexesHeadOnStartupThenEachHead(t *testing.T) {
	f := &fakeClient{}
	idx := start(t, f)
	waitFor(t, "startup index", slotIs(idx, 1))

	if got := idx.Current().StateRoot; got != (phase0.Root{1}) {
		t.Errorf("startup state root %s, want the head header's", got)
	}

	f.sendHead(2)
	waitFor(t, "slot 2", slotIs(idx, 2))
	if got := idx.Current().StateRoot; got != (phase0.Root{2}) {
		t.Errorf("state root %s", got)
	}
}

// A state that doesn't match its head event is not published, so the
// root is fetched again when it repeats.
func TestRejectsWrongOrMissingStates(t *testing.T) {
	for _, tt := range []struct {
		name string
		set  func(*fakeClient, bool)
	}{
		{"wrong slot", func(f *fakeClient, on bool) { f.wrongSlot = on }},
		{"no state", func(f *fakeClient, on bool) { f.noState = on }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeClient{}
			idx := start(t, f)
			waitFor(t, "startup index", slotIs(idx, 1))

			f.mu.Lock()
			tt.set(f, true)
			f.mu.Unlock()
			sendAndWait(t, idx, f, 7)
			if got := idx.Current().Slot; got != 1 {
				t.Errorf("slot %d after a rejected state, want 1", got)
			}

			f.mu.Lock()
			tt.set(f, false)
			f.mu.Unlock()
			f.sendHead(7)
			waitFor(t, "slot 7", slotIs(idx, 7))
			if got := idx.Current().StateRoot; got != (phase0.Root{7}) {
				t.Errorf("state root %s", got)
			}
		})
	}
}

func TestCoalescesHeadsDuringFetch(t *testing.T) {
	f := &fakeClient{release: make(chan struct{})}
	idx := start(t, f)

	// Startup fetch is now blocked. Heads 2..5 arrive meanwhile.
	waitFor(t, "startup fetch", func() bool { return len(f.requests()) == 1 })
	for s := byte(2); s <= 5; s++ {
		f.sendHead(s)
	}
	f.release <- struct{}{} // finish startup fetch
	f.release <- struct{}{} // finish the one coalesced fetch
	waitFor(t, "slot 5", slotIs(idx, 5))

	want := []string{phase0.Root{1}.String(), phase0.Root{5}.String()}
	got := f.requests()
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("requests %v, want %v", got, want)
	}
}

func TestSkipsAlreadyIndexedRoot(t *testing.T) {
	f := &fakeClient{}
	idx := start(t, f)
	// sendAndWait, not waitFor on the slot: the slot is published before
	// headsHandled goes up, and that late increment would end the repeat's
	// sendAndWait early.
	sendAndWait(t, idx, f, 7)
	if !slotIs(idx, 7)() {
		t.Fatalf("slot %d, want 7", idx.Current().Slot)
	}
	n := len(f.requests())

	// Let the repeat be handled on its own: sent together with 8, it
	// would be coalesced away and the test would pass without the check.
	sendAndWait(t, idx, f, 7)
	f.sendHead(8)
	waitFor(t, "slot 8", slotIs(idx, 8))
	if got := f.requests()[n:]; len(got) != 1 {
		t.Errorf("re-fetched an indexed root: %v", got)
	}
}

func TestKeepsPreviousIndexOnFailure(t *testing.T) {
	f := &fakeClient{}
	idx := start(t, f)
	waitFor(t, "startup index", slotIs(idx, 1))

	f.mu.Lock()
	f.fail = true
	f.mu.Unlock()
	sendAndWait(t, idx, f, 9)
	if n := len(f.requests()); n != 2 {
		t.Errorf("%d state requests, want 2", n)
	}
	if got := idx.Current().Slot; got != 1 {
		t.Errorf("slot %d after failed fetch, want 1", got)
	}
}

// Some nodes announce a head just before they can serve its state.
func TestRetriesStateNotFound(t *testing.T) {
	old := notFoundRetries
	notFoundRetries = []time.Duration{time.Millisecond, time.Millisecond}
	f := &fakeClient{}
	// Registered before start's cleanup, so it runs after Run has stopped.
	t.Cleanup(func() { notFoundRetries = old })
	idx := start(t, f)
	waitFor(t, "startup index", slotIs(idx, 1))

	f.mu.Lock()
	f.notFound = 2
	f.mu.Unlock()
	sendAndWait(t, idx, f, 2)
	if got := idx.Current().Slot; got != 2 {
		t.Errorf("slot %d after two 404s, want 2", got)
	}

	// A state that stays missing is given up on.
	f.mu.Lock()
	f.notFound = 100
	f.mu.Unlock()
	before := len(f.requests())
	sendAndWait(t, idx, f, 3)
	if n := len(f.requests()) - before; n != 3 {
		t.Errorf("%d requests for a missing state, want 3", n)
	}
	if got := idx.Current().Slot; got != 2 {
		t.Errorf("slot %d after a missing state, want 2", got)
	}
}

func TestSubscribesAgainWhenHeadsStop(t *testing.T) {
	f := &fakeClient{spec: map[string]any{"SLOTS_PER_EPOCH": uint64(32), "SLOT_DURATION_MS": uint64(5)}}
	idx := start(t, f)
	waitFor(t, "startup index", slotIs(idx, 1))
	f.mu.Lock()
	f.headSlot = 4
	first, firstCtx := f.head, f.subscriptions[0]
	f.mu.Unlock()

	// No head event names slot 4: only reading the head finds it.
	waitFor(t, "slot 4", slotIs(idx, 4))
	if firstCtx.Err() == nil {
		t.Error("the silent subscription is still open")
	}
	first(context.Background(), &apiv1.HeadEvent{Slot: 9, State: phase0.Root{9}})
	if ev := idx.latestHead.Load(); ev != nil {
		t.Errorf("took head %d from the replaced subscription", ev.Slot)
	}

	// The new subscription may reach a node that is behind.
	f.mu.Lock()
	f.headSlot = 2
	n := len(f.subscriptions)
	f.mu.Unlock()
	waitFor(t, "two more subscriptions", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.subscriptions) >= n+2
	})
	if got := idx.Current().Slot; got != 4 {
		t.Errorf("slot %d after reading an older head, want 4", got)
	}
}

func TestUsesSlotsPerEpochFromSpec(t *testing.T) {
	f := &fakeClient{spec: map[string]any{"SLOTS_PER_EPOCH": uint64(8), "SECONDS_PER_SLOT": 6 * time.Second}}
	idx := start(t, f)
	f.sendHead(17)
	waitFor(t, "slot 17", slotIs(idx, 17))
	if got := idx.Current().Epoch; got != 2 {
		t.Errorf("epoch %d at slot 17 with 8 slots per epoch, want 2", got)
	}
	// SECONDS_PER_SLOT, from a node without SLOT_DURATION_MS.
	if got := idx.Current().SlotDuration; got != 6*time.Second {
		t.Errorf("slot duration %s, want 6s", got)
	}
}

func TestSlotDurationMS(t *testing.T) {
	idx := start(t, &fakeClient{})
	waitFor(t, "first index", func() bool { return idx.Current() != nil })
	if got := idx.Current().SlotDuration; got != 12*time.Second {
		t.Errorf("slot duration %s, want 12s from SLOT_DURATION_MS", got)
	}
}

func TestRetriesUntilBeaconNodeIsUp(t *testing.T) {
	old := setupRetry
	setupRetry = time.Millisecond
	t.Cleanup(func() { setupRetry = old })
	f := &fakeClient{specFailures: 3}
	idx := start(t, f)
	waitFor(t, "first index", func() bool { return idx.Current() != nil })
}

func TestOptimisticStatusChangeOnSameRoot(t *testing.T) {
	f := &fakeClient{optimistic: true}
	idx := start(t, f)
	f.sendHead(7)
	waitFor(t, "slot 7", slotIs(idx, 7))
	first := idx.Current()
	if !first.Optimistic {
		t.Fatal("state from an optimistic head not marked optimistic")
	}
	n := len(f.requests())

	changed := idx.Changed()
	f.mu.Lock()
	f.optimistic = false
	f.mu.Unlock()
	f.sendHead(7)
	waitFor(t, "no longer optimistic", func() bool { return !idx.Current().Optimistic })
	// Closed just after the index is stored, so it may take a moment. If it
	// stayed open, the deposit gap would keep the optimistic index.
	waitFor(t, "Changed to close", func() bool {
		select {
		case <-changed:
			return true
		default:
			return false
		}
	})
	if got := idx.Current(); got == first || got.Slot != 7 {
		t.Errorf("index %p slot %d, want a new index for slot 7", got, got.Slot)
	}
	if !first.Optimistic {
		t.Error("the published index was changed")
	}
	if got := f.requests()[n:]; len(got) != 0 {
		t.Errorf("re-fetched the state: %v", got)
	}
}

func TestMarksOptimisticStates(t *testing.T) {
	f := &fakeClient{}
	idx := start(t, f)
	waitFor(t, "first index", slotIs(idx, 1))
	if idx.Current().Optimistic {
		t.Error("startup state marked optimistic")
	}
	f.mu.Lock()
	f.optimistic = true
	f.mu.Unlock()
	f.sendHead(7)
	waitFor(t, "slot 7", slotIs(idx, 7))
	if !idx.Current().Optimistic {
		t.Error("state from an optimistic head not marked optimistic")
	}
}

func TestRunFailsWithoutSlotDuration(t *testing.T) {
	f := &fakeClient{spec: map[string]any{"SLOTS_PER_EPOCH": uint64(32)}}
	err := NewIndexer(f, time.Second, slog.New(slog.DiscardHandler)).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "SECONDS_PER_SLOT") {
		t.Errorf("Run returned %v, want a slot duration error", err)
	}
}

func TestRunFailsWithoutSlotsPerEpoch(t *testing.T) {
	specs := map[string]map[string]any{
		"missing": {"SECONDS_PER_SLOT": 12 * time.Second},
		"zero":    {"SLOTS_PER_EPOCH": uint64(0)},
		"string":  {"SLOTS_PER_EPOCH": "32"},
	}
	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			f := &fakeClient{spec: spec}
			err := NewIndexer(f, time.Second, slog.New(slog.DiscardHandler)).Run(context.Background())
			if err == nil || !strings.Contains(err.Error(), "SLOTS_PER_EPOCH") {
				t.Errorf("Run returned %v, want a SLOTS_PER_EPOCH error", err)
			}
			if len(f.requests()) != 0 {
				t.Errorf("fetched states without a spec: %v", f.requests())
			}
		})
	}
}

func TestIndexMetrics(t *testing.T) {
	f := &fakeClient{}
	idx := start(t, f)
	reg := prometheus.NewRegistry()
	reg.MustRegister(idx.Collectors()...)
	waitFor(t, "first index", slotIs(idx, 1))

	if got := testutil.ToFloat64(idx.metrics.failures); got != 0 {
		t.Errorf("failures %v before any failure", got)
	}
	f.mu.Lock()
	f.fail = true
	f.mu.Unlock()
	f.sendHead(9)
	waitFor(t, "a failed fetch", func() bool { return testutil.ToFloat64(idx.metrics.failures) == 1 })

	want := `
# HELP launchpad_beacon_index_ready 1 once the first beacon index is built, otherwise 0.
# TYPE launchpad_beacon_index_ready gauge
launchpad_beacon_index_ready 1
# HELP launchpad_beacon_index_slot Slot of the current beacon index.
# TYPE launchpad_beacon_index_slot gauge
launchpad_beacon_index_slot 1
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "launchpad_beacon_index_ready", "launchpad_beacon_index_slot"); err != nil {
		t.Error(err)
	}
	if n := testutil.CollectAndCount(idx.metrics.seconds); n != 2 {
		t.Errorf("%d build time series, want fetch and build", n)
	}
}

func TestIndexCollectorBeforeFirstIndex(t *testing.T) {
	c := newIndexCollector(&Indexer{}, time.Now)
	// Only "ready 0": slot, age and validators are absent.
	if n := testutil.CollectAndCount(c); n != 1 {
		t.Errorf("%d series before the first index, want 1", n)
	}
	if got := testutil.ToFloat64(c); got != 0 {
		t.Errorf("ready %v, want 0", got)
	}
}

func TestIndexAge(t *testing.T) {
	genesis := time.Unix(1_600_000_000, 0)
	x := &Index{Slot: 10, GenesisTime: genesis, SlotDuration: 12 * time.Second}
	c := newIndexCollector(staticSource{x}, func() time.Time { return genesis.Add(125 * time.Second) })
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	want := `
# HELP launchpad_beacon_index_age_seconds Now minus the start of the indexed slot. Absent until the first index.
# TYPE launchpad_beacon_index_age_seconds gauge
launchpad_beacon_index_age_seconds 5
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "launchpad_beacon_index_age_seconds"); err != nil {
		t.Error(err)
	}
}

type staticSource struct{ x *Index }

func (s staticSource) Current() *Index { return s.x }

func TestChangedClosesOnPublish(t *testing.T) {
	f := &fakeClient{}
	idx := start(t, f)
	waitFor(t, "startup index", slotIs(idx, 1))
	changed := idx.Changed()
	select {
	case <-changed:
		t.Fatal("closed before a new index")
	default:
	}
	f.sendHead(2)
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("not closed after a new index")
	}
	if got := idx.Current().Slot; got != 2 {
		t.Errorf("slot = %d after Changed closed, want 2", got)
	}
	if idx.Changed() == changed {
		t.Error("Changed returned a closed channel")
	}
}
