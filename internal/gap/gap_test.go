package gap

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/deneb"
	"github.com/attestantio/go-eth2-client/spec/electra"
	"github.com/attestantio/go-eth2-client/spec/fulu"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ethereum/launchpad-backend/internal/beacon"
	"github.com/ethereum/launchpad-backend/internal/deposit"
	"github.com/ethereum/launchpad-backend/internal/execution"
)

// fakeEL is an execution chain of blocks keyed by hash. Hashes are
// {branch, number}, so branches can share heights.
type fakeEL struct {
	mu       sync.Mutex
	blocks   map[[32]byte]execution.Header
	logs     map[[32]byte][]execution.Log
	head     [32]byte
	calls    map[string]int
	failLogs bool
}

func newFakeEL() *fakeEL {
	return &fakeEL{blocks: map[[32]byte]execution.Header{}, logs: map[[32]byte][]execution.Log{}, calls: map[string]int{}}
}

func hashOf(branch byte, n uint64) [32]byte {
	var h [32]byte
	h[0] = branch
	binary.BigEndian.PutUint64(h[24:], n)
	return h
}

// extend adds blocks from+1 through to on branch, on top of parent (the
// block at height from), and makes the last one the head.
func (c *fakeEL) extend(branch byte, parent [32]byte, from, to uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for n := from + 1; n <= to; n++ {
		h := hashOf(branch, n)
		c.blocks[h] = execution.Header{Number: n, Hash: h, ParentHash: parent, Time: 1000 + 12*n}
		parent = h
	}
	c.head = parent
}

func (c *fakeEL) addDeposit(t *testing.T, block [32]byte, pk byte) {
	t.Helper()
	data, err := deposit.Event{Pubkey: phase0.BLSPubKey{pk}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.logs[block] = append(c.logs[block], execution.Log{BlockHash: block, Data: data})
}

func (c *fakeEL) count(method string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[method]
}

func (c *fakeEL) LatestHeader(context.Context) (execution.Header, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls["latest"]++
	return c.blocks[c.head], nil
}

func (c *fakeEL) HeaderByHash(_ context.Context, hash [32]byte) (execution.Header, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls["header"]++
	h, ok := c.blocks[hash]
	if !ok {
		return execution.Header{}, execution.ErrNotFound
	}
	return h, nil
}

func (c *fakeEL) LogsByBlockHash(_ context.Context, _ [20]byte, _ [32]byte, hash [32]byte) ([]execution.Log, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls["logs"]++
	if c.failLogs {
		return nil, errors.New("eth_getLogs failed")
	}
	return c.logs[hash], nil
}

// fakeSource is an IndexSource whose index tests set.
type fakeSource struct {
	mu      sync.Mutex
	idx     *beacon.Index
	changed chan struct{}
}

func (s *fakeSource) Current() *beacon.Index {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.idx
}

func (s *fakeSource) Changed() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

func (s *fakeSource) set(idx *beacon.Index) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.idx = idx
	if s.changed != nil {
		close(s.changed)
		s.changed = nil
	}
}

// index builds a Fulu index whose coverage hash is coverage, with one
// validator (pubkey 0xee) and one pending deposit (pubkey 0xef).
func index(t *testing.T, coverage [32]byte) *beacon.Index {
	t.Helper()
	state := &spec.VersionedBeaconState{Version: spec.DataVersionFulu, Fulu: &fulu.BeaconState{
		Validators:                   []*phase0.Validator{{PublicKey: phase0.BLSPubKey{0xee}, WithdrawalCredentials: make([]byte, 32)}},
		Balances:                     []phase0.Gwei{0},
		PendingDeposits:              []*electra.PendingDeposit{{Pubkey: phase0.BLSPubKey{0xef}}},
		LatestExecutionPayloadHeader: &deneb.ExecutionPayloadHeader{BlockHash: coverage},
	}}
	idx, err := beacon.BuildIndex(state, phase0.Root{}, 32)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

func newGap(el *fakeEL, src *fakeSource, poll time.Duration) *Gap {
	return New(el, src, Config{MaxBlocks: 64, Poll: poll}, slog.New(slog.NewTextHandler(io.Discard, nil)))
}

// refresh refreshes g and returns its snapshot.
func refresh(t *testing.T, g *Gap) *Snapshot {
	t.Helper()
	if err := g.refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	return g.Current()
}

// deposited checks which of pks s reports as deposited.
func deposited(t *testing.T, s *Snapshot, want map[byte]bool) {
	t.Helper()
	for pk, w := range want {
		if got := s.Deposited(phase0.BLSPubKey{pk}); got != w {
			t.Errorf("Deposited(%#x) = %v, want %v", pk, got, w)
		}
	}
}

// The case reproduced on Hoodi: a deposit in the newest payload, which no
// state covers yet.
func TestFindsDepositInUncoveredBlock(t *testing.T) {
	el := newFakeEL()
	el.extend(0, [32]byte{}, 0, 10)
	el.addDeposit(t, hashOf(0, 10), 1)
	el.addDeposit(t, hashOf(0, 9), 2) // in the coverage block: the state has it
	src := &fakeSource{idx: index(t, hashOf(0, 9))}
	s := refresh(t, newGap(el, src, time.Hour))
	if !s.Valid || s.Blocks != 1 || s.Head.Number != 10 {
		t.Fatalf("snapshot %+v", s)
	}
	// 1 is in the gap; 0xee and 0xef are in the state; 3 is nowhere.
	deposited(t, s, map[byte]bool{1: true, 2: false, 0xee: true, 0xef: true, 3: false})
	if el.count("logs") != 1 {
		t.Errorf("fetched logs %d times, want once (not the coverage block)", el.count("logs"))
	}
}

// A missed slot leaves a gap of more than one block.
func TestMultiBlockGap(t *testing.T) {
	el := newFakeEL()
	el.extend(0, [32]byte{}, 0, 10)
	el.addDeposit(t, hashOf(0, 8), 1)
	el.addDeposit(t, hashOf(0, 10), 2)
	s := refresh(t, newGap(el, &fakeSource{idx: index(t, hashOf(0, 7))}, time.Hour))
	if !s.Valid || s.Blocks != 3 {
		t.Fatalf("snapshot %+v", s)
	}
	deposited(t, s, map[byte]bool{1: true, 2: true})
}

// Under Gloas an empty parent leaves the coverage hash where it was while
// the execution head moves on. Each refresh fetches only the new blocks.
func TestCoverageUnchangedWhileHeadAdvances(t *testing.T) {
	el := newFakeEL()
	el.extend(0, [32]byte{}, 0, 10)
	g := newGap(el, &fakeSource{idx: index(t, hashOf(0, 9))}, time.Hour)
	refresh(t, g)
	el.extend(0, hashOf(0, 10), 10, 12)
	el.addDeposit(t, hashOf(0, 11), 1)
	s := refresh(t, g)
	if !s.Valid || s.Blocks != 3 {
		t.Fatalf("snapshot %+v", s)
	}
	deposited(t, s, map[byte]bool{1: true})
	if got := el.count("logs"); got != 3 {
		t.Errorf("fetched logs %d times, want 3 (blocks 10, 11, 12 once each)", got)
	}
}

// A reorg inside the gap: the walk follows the new branch, and the old
// branch's deposits drop out.
func TestReorgInsideGap(t *testing.T) {
	el := newFakeEL()
	el.extend(0, [32]byte{}, 0, 10)
	el.addDeposit(t, hashOf(0, 10), 1)
	g := newGap(el, &fakeSource{idx: index(t, hashOf(0, 8))}, time.Hour)
	deposited(t, refresh(t, g), map[byte]bool{1: true})

	el.extend(1, hashOf(0, 8), 8, 11)
	el.addDeposit(t, hashOf(1, 10), 2)
	s := refresh(t, g)
	if !s.Valid || s.Blocks != 3 || s.Head.Hash != hashOf(1, 11) {
		t.Fatalf("snapshot %+v", s)
	}
	deposited(t, s, map[byte]bool{1: false, 2: true})
}

// A gap that doesn't reach the coverage hash can't answer.
func TestInvalidGaps(t *testing.T) {
	cases := []struct {
		name     string
		coverage [32]byte
	}{
		{"more than MaxBlocks behind", hashOf(0, 1)},
		{"unknown to the execution node", hashOf(9, 99)},
		{"on another branch", hashOf(1, 90)},
		{"ahead of the execution head", hashOf(0, 101)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			el := newFakeEL()
			el.extend(0, [32]byte{}, 0, 101)
			el.extend(1, hashOf(0, 80), 80, 95)
			el.extend(0, hashOf(0, 100), 100, 100) // head back on branch 0, at 100
			s := refresh(t, newGap(el, &fakeSource{idx: index(t, c.coverage)}, time.Hour))
			if s.Valid || s.Blocks != 0 {
				t.Fatalf("snapshot %+v", s)
			}
			deposited(t, s, map[byte]bool{0xee: true, 1: false})
		})
	}
}

func TestNoCoverageIsInvalid(t *testing.T) {
	el := newFakeEL()
	el.extend(0, [32]byte{}, 0, 10)
	state := &spec.VersionedBeaconState{Version: spec.DataVersionDeneb, Deneb: &deneb.BeaconState{}}
	idx, err := beacon.BuildIndex(state, phase0.Root{}, 32)
	if err != nil {
		t.Fatal(err)
	}
	if s := refresh(t, newGap(el, &fakeSource{idx: idx}, time.Hour)); s.Valid {
		t.Fatalf("a Deneb index gave a valid gap")
	}
}

func TestFailedRefreshKeepsSnapshot(t *testing.T) {
	el := newFakeEL()
	el.extend(0, [32]byte{}, 0, 10)
	g := newGap(el, &fakeSource{idx: index(t, hashOf(0, 9))}, time.Hour)
	before := refresh(t, g)
	el.extend(0, hashOf(0, 10), 10, 11)
	el.failLogs = true
	if err := g.refresh(context.Background()); err == nil {
		t.Fatal("refresh succeeded")
	}
	if g.Current() != before {
		t.Error("a failed refresh replaced the snapshot")
	}
	if got := testutil.ToFloat64(g.metrics.rpcErrors.WithLabelValues("eth_getLogs")); got != 1 {
		t.Errorf("eth_getLogs errors = %v, want 1", got)
	}
}

func TestNoSnapshotBeforeIndex(t *testing.T) {
	el := newFakeEL()
	el.extend(0, [32]byte{}, 0, 10)
	if s := refresh(t, newGap(el, &fakeSource{}, time.Hour)); s != nil {
		t.Fatalf("snapshot %+v before the first index", s)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func run(t *testing.T, g *Gap) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- g.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

// A new index refreshes the gap at once, and each snapshot holds the index
// it was walked from, even while the source moves on.
// While the execution node fails, a snapshot too old to serve must not keep
// its index in memory.
func TestExpireDropsTheIndex(t *testing.T) {
	el := newFakeEL()
	el.extend(0, [32]byte{}, 0, 10)
	g := newGap(el, &fakeSource{idx: index(t, hashOf(0, 9))}, time.Hour)
	g.cfg.MaxAge = 36 * time.Second
	g.expire(time.Now()) // nothing to expire yet
	before := refresh(t, g)

	g.expire(before.HeadTime().Add(g.cfg.MaxAge))
	if g.Current() != before {
		t.Fatal("a snapshot that can still be served expired")
	}
	g.expire(before.HeadTime().Add(g.cfg.MaxAge + time.Second))
	if s := g.Current(); s.Index != nil || s.Valid || s.Head != before.Head {
		t.Errorf("snapshot %+v, want only the head", s)
	}

	// The node answers again.
	if s := refresh(t, g); s.Index == nil || !s.Valid {
		t.Errorf("snapshot %+v after recovery", s)
	}
}

func TestRunExpiresTheSnapshotWhenRefreshesFail(t *testing.T) {
	el := newFakeEL()
	el.extend(0, [32]byte{}, 0, 10) // block times are decades old
	g := newGap(el, &fakeSource{idx: index(t, hashOf(0, 9))}, time.Millisecond)
	run(t, g)
	waitFor(t, "first snapshot", func() bool { s := g.Current(); return s != nil && s.Valid })
	el.mu.Lock()
	el.failLogs = true
	el.mu.Unlock()
	el.extend(0, hashOf(0, 10), 10, 11)
	waitFor(t, "the index to be dropped", func() bool { return g.Current().Index == nil })
}

func TestRunRefreshesOnNewIndex(t *testing.T) {
	el := newFakeEL()
	el.extend(0, [32]byte{}, 0, 10)
	first, second := index(t, hashOf(0, 8)), index(t, hashOf(0, 9))
	src := &fakeSource{idx: first}
	g := newGap(el, src, time.Hour) // no polls during the test
	run(t, g)
	waitFor(t, "first snapshot", func() bool { s := g.Current(); return s != nil && s.Index == first })
	if s := g.Current(); s.Blocks != 2 {
		t.Errorf("first snapshot has %d blocks, want 2", s.Blocks)
	}
	src.set(second)
	waitFor(t, "snapshot for the new index", func() bool { return g.Current().Index == second })
	if s := g.Current(); !s.Valid || s.Blocks != 1 {
		t.Errorf("snapshot %+v", s)
	}
}

func TestRunPollsTheHead(t *testing.T) {
	el := newFakeEL()
	el.extend(0, [32]byte{}, 0, 10)
	g := newGap(el, &fakeSource{idx: index(t, hashOf(0, 9))}, time.Millisecond)
	run(t, g)
	waitFor(t, "first snapshot", func() bool { return g.Current() != nil })
	// The logs first: a block's logs never change once it is the head.
	el.addDeposit(t, hashOf(0, 11), 1)
	el.extend(0, hashOf(0, 10), 10, 11)
	waitFor(t, "head 11", func() bool { return g.Current().Head.Number == 11 })
	deposited(t, g.Current(), map[byte]bool{1: true})
}

func TestMetrics(t *testing.T) {
	el := newFakeEL()
	el.extend(0, [32]byte{}, 0, 10)
	g := newGap(el, &fakeSource{idx: index(t, hashOf(0, 8))}, time.Hour)
	c := snapshotCollector{g: g, now: func() time.Time { return time.Unix(1000+12*10+5, 0) }}
	if n := testutil.CollectAndCount(c); n != 0 {
		t.Errorf("%d series before the first snapshot", n)
	}
	refresh(t, g)
	want := `
# HELP launchpad_deposit_gap_blocks Execution blocks in the current deposit gap.
# TYPE launchpad_deposit_gap_blocks gauge
launchpad_deposit_gap_blocks 2
# HELP launchpad_deposit_gap_valid 1 when the deposit gap reaches the index's coverage hash, otherwise 0.
# TYPE launchpad_deposit_gap_valid gauge
launchpad_deposit_gap_valid 1
# HELP launchpad_execution_head_age_seconds Now minus the deposit gap's execution head timestamp.
# TYPE launchpad_execution_head_age_seconds gauge
launchpad_execution_head_age_seconds 5
`
	if err := testutil.CollectAndCompare(c, strings.NewReader(want)); err != nil {
		t.Error(err)
	}
}
