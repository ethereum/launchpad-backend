// Package gap tracks the deposit gap: the execution blocks after the
// beacon index's coverage hash, whose deposits no beacon state holds yet.
//
// The double-deposit check reports a pubkey as never deposited only if it
// is in neither the index nor the gap, and the gap reaches a recent
// execution head. See "Deposit gap" in DESIGN.md.
package gap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"

	"github.com/ethereum/launchpad-backend/internal/beacon"
	"github.com/ethereum/launchpad-backend/internal/deposit"
	"github.com/ethereum/launchpad-backend/internal/execution"
)

// Execution is the subset of an execution node's JSON-RPC API the gap
// uses. *execution.RPC implements it.
type Execution interface {
	LatestHeader(ctx context.Context) (execution.Header, error)
	// HeaderByHash returns an error wrapping execution.ErrNotFound if the
	// node doesn't have the block.
	HeaderByHash(ctx context.Context, hash [32]byte) (execution.Header, error)
	LogsByBlockHash(ctx context.Context, contract [20]byte, topic [32]byte, hash [32]byte) ([]execution.Log, error)
}

// IndexSource is the beacon index. *beacon.Indexer implements it.
type IndexSource interface {
	Current() *beacon.Index
	// Changed is closed when the next index is published.
	Changed() <-chan struct{}
}

// Snapshot is one walk of the gap, for one index. It is never modified
// after it is published.
type Snapshot struct {
	// Index is the index the gap was walked from. Use it, not the
	// Indexer's current one, so the state and the gap belong together. It
	// is nil once the snapshot is older than Config.MaxAge.
	Index *beacon.Index
	// Valid is whether the walk from Head reached the index's coverage
	// hash. If not, the gap can't say a key was never deposited.
	Valid bool
	// Head is the execution head the walk started from.
	Head execution.Header
	// Blocks is the number of blocks in the gap: Head back to, but not
	// including, the coverage block. 0 if the walk isn't valid.
	Blocks int

	pubkeys map[phase0.BLSPubKey]struct{}
}

// NewSnapshot returns a valid Snapshot of a gap of blocks blocks from head
// back to idx's coverage hash, holding pubkeys' deposits.
func NewSnapshot(idx *beacon.Index, head execution.Header, blocks int, pubkeys []phase0.BLSPubKey) *Snapshot {
	set := make(map[phase0.BLSPubKey]struct{}, len(pubkeys))
	for _, pk := range pubkeys {
		set[pk] = struct{}{}
	}
	return &Snapshot{Index: idx, Valid: true, Head: head, Blocks: blocks, pubkeys: set}
}

// Deposited reports whether pk is in the snapshot's index or its gap. A
// false answer means "never deposited" only if the snapshot is Valid and
// fresh, and its Index is not optimistic: the caller checks those first.
// The snapshot must be Valid: others may have no Index.
func (s *Snapshot) Deposited(pk phase0.BLSPubKey) bool {
	if s.Index.Deposited(pk) {
		return true
	}
	_, ok := s.pubkeys[pk]
	return ok
}

// Config configures a Gap.
type Config struct {
	// Contract is the deposit contract's address.
	Contract [20]byte
	// MaxBlocks is the most blocks the walk follows before it gives up and
	// marks the gap invalid.
	MaxBlocks int
	// Poll is how often to poll the execution head.
	Poll time.Duration
	// MaxAge is how old a Snapshot's head may be before the deposits
	// endpoint stops trusting it.
	MaxAge time.Duration
}

// refreshTimeout bounds one refresh's calls to the execution node.
const refreshTimeout = 15 * time.Second

// block is a cached gap block: its header and its deposits' pubkeys.
type block struct {
	header  execution.Header
	pubkeys []phase0.BLSPubKey
	// logs is whether pubkeys has been fetched. Headers walked past
	// below the coverage block don't need their logs.
	logs bool
}

// Gap keeps a Snapshot of the deposit gap for the latest index.
type Gap struct {
	el      Execution
	src     IndexSource
	cfg     Config
	log     *slog.Logger
	metrics *metrics

	current atomic.Pointer[Snapshot]
	// cache holds the blocks of the last walk, by hash, so a refresh
	// fetches only blocks it hasn't seen. Only Run's goroutine uses it.
	cache map[[32]byte]*block
}

// New returns a Gap that walks el's chain back to src's indexes.
func New(el Execution, src IndexSource, cfg Config, log *slog.Logger) *Gap {
	m := newMetrics()
	return &Gap{
		el:      instrumented{Execution: el, errors: m.rpcErrors},
		src:     src,
		cfg:     cfg,
		log:     log,
		metrics: m,
		cache:   map[[32]byte]*block{},
	}
}

// Current returns the latest Snapshot, or nil before the first one.
func (g *Gap) Current() *Snapshot {
	return g.current.Load()
}

// Run refreshes the gap on every new index and every Poll until ctx is
// cancelled. A failed refresh keeps the previous Snapshot: its head ages,
// so the deposits endpoint's freshness rule stops trusting it, and expire
// then drops its index.
func (g *Gap) Run(ctx context.Context) error {
	ticker := time.NewTicker(g.cfg.Poll)
	defer ticker.Stop()
	for {
		// Ask before refreshing, so an index published during the
		// refresh wakes the next one.
		changed := g.src.Changed()
		if err := g.refresh(ctx); err != nil && ctx.Err() == nil {
			g.log.Warn("deposit gap refresh failed", "err", err)
			g.expire(time.Now())
		}
		select {
		case <-ctx.Done():
			return nil
		case <-changed:
		case <-ticker.C:
		}
	}
}

// expire replaces a Snapshot too old to be served with an invalid one that
// has the same head but no index. Otherwise the old index, hundreds of MB,
// would stay in memory for as long as the execution node fails.
func (g *Gap) expire(now time.Time) {
	s := g.current.Load()
	if s == nil || s.Index == nil || now.Sub(s.HeadTime()) <= g.cfg.MaxAge {
		return
	}
	g.current.Store(&Snapshot{Head: s.Head})
}

// refresh walks the gap for the current index and publishes it.
func (g *Gap) refresh(ctx context.Context) error {
	idx := g.src.Current()
	if idx == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, refreshTimeout)
	defer cancel()
	head, err := g.el.LatestHeader(ctx)
	if err != nil {
		return err
	}
	s, err := g.walk(ctx, idx, head)
	if err != nil {
		return err
	}
	if prev := g.current.Load(); prev != nil && prev.Valid && !s.Valid && prev.Index == idx {
		g.log.Warn("deposit gap no longer reaches the coverage hash",
			"coverage", fmt.Sprintf("%#x", idx.CoverageHash), "head", head.Number)
	}
	g.current.Store(s)
	return nil
}

// walk follows parent hashes from head back to idx's coverage hash, and
// collects the deposit pubkeys of the blocks in between.
func (g *Gap) walk(ctx context.Context, idx *beacon.Index, head execution.Header) (*Snapshot, error) {
	invalid := &Snapshot{Index: idx, Head: head}
	if !idx.HasCoverage {
		return invalid, nil
	}
	// The coverage block's number bounds the walk. If the execution node
	// doesn't have the block, it is behind the beacon node or on another
	// chain.
	cov, err := g.header(ctx, idx.CoverageHash)
	if errors.Is(err, execution.ErrNotFound) {
		return invalid, nil
	}
	if err != nil {
		return nil, err
	}
	if head.Number < cov.header.Number || head.Number-cov.header.Number > uint64(g.cfg.MaxBlocks) { //nolint:gosec // MaxBlocks is validated positive
		return invalid, nil
	}

	walked := map[[32]byte]*block{cov.header.Hash: cov}
	var pubkeys []phase0.BLSPubKey
	h := head
	for h.Number > cov.header.Number {
		b, err := g.withLogs(ctx, h)
		if err != nil {
			return nil, err
		}
		walked[h.Hash] = b
		pubkeys = append(pubkeys, b.pubkeys...)
		parent, err := g.header(ctx, h.ParentHash)
		if err != nil {
			return nil, err
		}
		if parent.header.Number != h.Number-1 {
			return nil, fmt.Errorf("block %d's parent is block %d", h.Number, parent.header.Number)
		}
		h = parent.header
	}
	// Keep only this walk's blocks: anything else is behind the coverage
	// block or on a branch the head left.
	g.cache = walked
	if h.Hash != cov.header.Hash {
		// The head's ancestor at the coverage height is another block:
		// the index is on another branch than the execution node.
		return invalid, nil
	}
	return NewSnapshot(idx, head, int(head.Number-cov.header.Number), pubkeys), nil //nolint:gosec // at most MaxBlocks
}

// header returns the block with hash from the cache, or fetches its header.
func (g *Gap) header(ctx context.Context, hash [32]byte) (*block, error) {
	if b, ok := g.cache[hash]; ok {
		return b, nil
	}
	h, err := g.el.HeaderByHash(ctx, hash)
	if err != nil {
		return nil, err
	}
	b := &block{header: h}
	g.cache[hash] = b
	return b, nil
}

// withLogs returns the block h, with its deposits' pubkeys.
func (g *Gap) withLogs(ctx context.Context, h execution.Header) (*block, error) {
	b, ok := g.cache[h.Hash]
	if ok && b.logs {
		return b, nil
	}
	logs, err := g.el.LogsByBlockHash(ctx, g.cfg.Contract, deposit.EventTopic, h.Hash)
	if err != nil {
		return nil, err
	}
	pubkeys := make([]phase0.BLSPubKey, 0, len(logs))
	for _, l := range logs {
		if l.Removed {
			continue
		}
		if l.BlockHash != h.Hash {
			return nil, fmt.Errorf("asked for the logs of block %#x, got one from %#x", h.Hash, l.BlockHash)
		}
		// A log we can't decode could be a deposit: fail rather than
		// skip it.
		e, err := deposit.Decode(l.Data)
		if err != nil {
			return nil, fmt.Errorf("block %d: %w", h.Number, err)
		}
		pubkeys = append(pubkeys, e.Pubkey)
	}
	b = &block{header: h, pubkeys: pubkeys, logs: true}
	g.cache[h.Hash] = b
	return b, nil
}
