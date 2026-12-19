package beacon

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/api"
	apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/fulu"
	"github.com/attestantio/go-eth2-client/spec/phase0"
)

// fakeClient serves states whose slot is the first byte of the requested
// state root. "head" is served as slot 1.
type fakeClient struct {
	mu        sync.Mutex
	head      func(context.Context, *apiv1.HeadEvent)
	requested []string
	release   chan struct{} // if non-nil, each fetch waits for a value
	fail      bool
	// spec is served by Spec. nil means SLOTS_PER_EPOCH 32.
	spec map[string]any
}

func (f *fakeClient) Spec(context.Context, *api.SpecOpts) (*api.Response[map[string]any], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.spec == nil {
		return &api.Response[map[string]any]{Data: map[string]any{"SLOTS_PER_EPOCH": uint64(32)}}, nil
	}
	return &api.Response[map[string]any]{Data: f.spec}, nil
}

func (f *fakeClient) Events(_ context.Context, opts *api.EventsOpts) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.head = opts.HeadHandler
	return nil
}

func (f *fakeClient) BeaconState(ctx context.Context, opts *api.BeaconStateOpts) (*api.Response[*spec.VersionedBeaconState], error) {
	f.mu.Lock()
	f.requested = append(f.requested, opts.State)
	release, fail := f.release, f.fail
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
	slot := phase0.Slot(1)
	if opts.State != "head" {
		root, err := hex.DecodeString(strings.TrimPrefix(opts.State, "0x"))
		if err != nil || len(root) != 32 {
			return nil, fmt.Errorf("bad state id %q", opts.State)
		}
		slot = phase0.Slot(root[0])
	}
	return &api.Response[*spec.VersionedBeaconState]{Data: &spec.VersionedBeaconState{
		Version: spec.DataVersionFulu,
		Fulu:    &fulu.BeaconState{Slot: slot},
	}}, nil
}

func (f *fakeClient) sendHead(slot byte) {
	f.mu.Lock()
	h := f.head
	f.mu.Unlock()
	h(context.Background(), &apiv1.HeadEvent{Slot: phase0.Slot(slot), State: phase0.Root{slot}})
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

func slotIs(idx *Indexer, slot phase0.Slot) func() bool {
	return func() bool { c := idx.Current(); return c != nil && c.Slot == slot }
}

func TestIndexesHeadOnStartupThenEachHead(t *testing.T) {
	f := &fakeClient{}
	idx := start(t, f)
	waitFor(t, "startup index", slotIs(idx, 1))

	f.sendHead(2)
	waitFor(t, "slot 2", slotIs(idx, 2))
	if got := idx.Current().StateRoot; got != (phase0.Root{2}) {
		t.Errorf("state root %s", got)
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

	want := []string{"head", phase0.Root{5}.String()}
	got := f.requests()
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("requests %v, want %v", got, want)
	}
}

func TestSkipsAlreadyIndexedRoot(t *testing.T) {
	f := &fakeClient{}
	idx := start(t, f)
	f.sendHead(7)
	waitFor(t, "slot 7", slotIs(idx, 7))
	n := len(f.requests())

	f.sendHead(7)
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
	f.sendHead(9)
	waitFor(t, "failed fetch", func() bool { return len(f.requests()) == 2 })
	time.Sleep(10 * time.Millisecond)
	if got := idx.Current().Slot; got != 1 {
		t.Errorf("slot %d after failed fetch, want 1", got)
	}
}

func TestUsesSlotsPerEpochFromSpec(t *testing.T) {
	f := &fakeClient{spec: map[string]any{"SLOTS_PER_EPOCH": uint64(8)}}
	idx := start(t, f)
	f.sendHead(17)
	waitFor(t, "slot 17", slotIs(idx, 17))
	if got := idx.Current().Epoch; got != 2 {
		t.Errorf("epoch %d at slot 17 with 8 slots per epoch, want 2", got)
	}
}

func TestRunFailsWithoutSlotsPerEpoch(t *testing.T) {
	specs := map[string]map[string]any{
		"missing": {"SECONDS_PER_SLOT": uint64(12)},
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
