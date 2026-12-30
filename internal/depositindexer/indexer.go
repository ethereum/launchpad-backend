// Package depositindexer follows the execution chain and records, for each
// (sender, pubkey) pair, the sender's first deposit of that pubkey.
//
// It reads ranges of blocks up to head - confirmations, checks that every
// call of a range saw the same branch, and commits the range and the cursor
// in one transaction. A cursor block that is no longer canonical means a
// reorg: the index is rewound and re-read from there.
package depositindexer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/ethereum/launchpad-backend/internal/deposit"
	"github.com/ethereum/launchpad-backend/internal/execution"
	"github.com/ethereum/launchpad-backend/internal/network"
	"github.com/ethereum/launchpad-backend/internal/store"
)

// Execution is the subset of an execution node's JSON-RPC API the indexer
// uses. *execution.RPC implements it.
type Execution interface {
	ChainID(ctx context.Context) (uint64, error)
	BlockNumber(ctx context.Context) (uint64, error)
	// Headers returns the canonical headers at the given heights, in order.
	Headers(ctx context.Context, numbers []uint64) ([]execution.Header, error)
	// Logs returns the logs with the given topic 0 emitted by contract in
	// blocks from through to, inclusive.
	Logs(ctx context.Context, contract [20]byte, topic [32]byte, from, to uint64) ([]execution.Log, error)
	// Senders returns the sender of each transaction, in order.
	Senders(ctx context.Context, txs [][32]byte) ([][20]byte, error)
}

// Store is the subset of store.Store the indexer uses.
type Store interface {
	Cursor(ctx context.Context) (*store.Cursor, error)
	// CommitRange and Rewind write only if the stored cursor is still
	// from, else return store.ErrCursorMoved.
	// CommitRange returns how many rows it inserted.
	CommitRange(ctx context.Context, from *store.Cursor, deposits []store.Deposit, to store.Cursor) (int, error)
	Rewind(ctx context.Context, from, to store.Cursor) error
	// Analyze refreshes the query planner's statistics for the deposits.
	Analyze(ctx context.Context) error
}

// Config configures an Indexer.
type Config struct {
	Network       network.Params
	Confirmations uint64        // blocks to stay behind head
	Rewind        uint64        // blocks to re-index after a reorg
	LogRange      uint64        // most blocks per eth_getLogs call
	PollInterval  time.Duration // wait when caught up, and after an error
}

// Indexer follows the execution chain into a Store.
type Indexer struct {
	el      Execution
	st      Store
	cfg     Config
	log     *slog.Logger
	domain  [32]byte
	metrics *metrics

	// span is the current range size: halved when reading a range fails,
	// doubled back towards LogRange after each success.
	span uint64

	lastProgress time.Time
	caughtUp     bool
	analyzed     bool // statistics refreshed since this process caught up
}

// errBranchChanged means a range's calls did not all see one branch. The
// range is discarded and retried.
var errBranchChanged = errors.New("chain changed while reading the range")

// New returns an Indexer.
func New(el Execution, st Store, cfg Config, log *slog.Logger) *Indexer {
	m := newMetrics()
	return &Indexer{
		el:      instrumented{Execution: el, errors: m.rpcErrors},
		st:      st,
		cfg:     cfg,
		log:     log,
		domain:  deposit.Domain(cfg.Network.GenesisForkVersion),
		metrics: m,
		span:    max(cfg.LogRange, 1),
	}
}

// Run indexes until ctx is cancelled. It returns an error only for a
// problem retrying can't fix: the execution node or the database belongs
// to another chain, or a reorg reaches below the start block. Every other
// error is logged and retried after PollInterval.
func (x *Indexer) Run(ctx context.Context) error {
	if err := x.checkChain(ctx); err != nil {
		return err
	}
	for {
		progressed, err := x.step(ctx)
		if ctx.Err() != nil {
			return nil
		}
		var fatal *fatalError
		if errors.As(err, &fatal) {
			return fatal.err
		}
		if err != nil {
			x.log.Warn("indexing step failed; retrying", "err", err, "range", x.span)
		}
		if err != nil || !progressed {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(x.cfg.PollInterval):
			}
		}
	}
}

type fatalError struct{ err error }

func (e *fatalError) Error() string { return e.err.Error() }

// checkChain refuses an execution node or database for another chain.
func (x *Indexer) checkChain(ctx context.Context) error {
	p := x.cfg.Network
	id, err := x.el.ChainID(ctx)
	if err != nil {
		return err
	}
	if id != p.ChainID {
		return fmt.Errorf("execution node is on chain %d, but network %s is chain %d", id, p.Name, p.ChainID)
	}
	cur, err := x.st.Cursor(ctx)
	if err != nil {
		return err
	}
	if cur != nil && (cur.ChainID != p.ChainID || cur.Contract != p.DepositContract) {
		return fmt.Errorf("database was indexed for chain %d, contract %x; refusing to index chain %d, contract %x",
			cur.ChainID, cur.Contract, p.ChainID, p.DepositContract)
	}
	return nil
}

// step indexes one range, or handles a reorg. It reports whether it made
// progress, so Run knows whether to wait.
func (x *Indexer) step(ctx context.Context) (bool, error) {
	cur, err := x.st.Cursor(ctx)
	if err != nil {
		return false, err
	}
	head, err := x.el.BlockNumber(ctx)
	if err != nil {
		return false, err
	}
	x.metrics.setCursor(cur, head)
	if head < x.cfg.Confirmations {
		return false, nil
	}
	target := head - x.cfg.Confirmations

	from := x.cfg.Network.StartBlock
	if cur != nil {
		hs, err := x.el.Headers(ctx, []uint64{cur.BlockNumber})
		if err != nil {
			return false, err
		}
		if hs[0].Hash != cur.BlockHash {
			return true, x.rewind(ctx, cur)
		}
		from = cur.BlockNumber + 1
	}
	if from > target {
		if !x.caughtUp && cur != nil {
			x.caughtUp = true
			x.log.Info("caught up", "block", cur.BlockNumber, "head", head)
		}
		if !x.analyzed && cur != nil {
			// After a backfill, before autovacuum gets to it, the planner's
			// statistics can predate most of the table. Once per process
			// is enough: following the head adds few rows.
			if err := x.st.Analyze(ctx); err != nil {
				x.log.Warn("refreshing deposit statistics failed; autovacuum will", "err", err)
			}
			x.analyzed = true
		}
		return false, nil
	}
	to := min(from+x.span-1, target)
	n, err := x.indexRange(ctx, cur, from, to)
	if err != nil {
		return false, err
	}
	x.span = min(x.span*2, max(x.cfg.LogRange, 1))
	x.report(to, target, n)
	return true, nil
}

func (x *Indexer) report(block, target uint64, deposits int) {
	x.log.Debug("indexed range", "to", block, "target", target, "deposits", deposits)
	if block < target {
		x.caughtUp = false
	}
	if time.Since(x.lastProgress) >= 30*time.Second {
		x.lastProgress = time.Now()
		x.log.Info("indexing", "block", block, "target", target, "behind", target-block)
	}
}

// rewind moves the cursor back Rewind blocks, deleting the deposits above.
// Only the cursor's own hash is stored, so a reorg deeper than Rewind plus
// Confirmations blocks would go unnoticed below the new cursor. The
// defaults, 64 and 12, are past Mainnet finality.
func (x *Indexer) rewind(ctx context.Context, cur *store.Cursor) error {
	start := x.cfg.Network.StartBlock
	if cur.BlockNumber < start+x.cfg.Rewind {
		return &fatalError{fmt.Errorf("reorg at block %d reaches below the start block %d: reset the database", cur.BlockNumber, start)}
	}
	to := cur.BlockNumber - x.cfg.Rewind
	hs, err := x.el.Headers(ctx, []uint64{to})
	if err != nil {
		return err
	}
	if err := x.st.Rewind(ctx, *cur, x.cursorAt(hs[0])); err != nil {
		return err
	}
	x.metrics.rewinds.Inc()
	x.log.Warn("reorg: cursor block no longer canonical; rewound", "cursor", cur.BlockNumber, "to", to)
	return nil
}

func (x *Indexer) cursorAt(h execution.Header) store.Cursor {
	return store.Cursor{
		ChainID:     x.cfg.Network.ChainID,
		Contract:    x.cfg.Network.DepositContract,
		BlockNumber: h.Number,
		BlockHash:   h.Hash,
		BlockTime:   h.Time,
	}
}

// indexRange reads blocks from through to and commits their first
// deposits with the cursor at to. cur is the cursor they build on (nil:
// nothing indexed yet): block from must build on it, and the commit fails
// if the stored cursor moved meanwhile. It returns the number of deposits
// read.
func (x *Indexer) indexRange(ctx context.Context, cur *store.Cursor, from, to uint64) (int, error) {
	p := x.cfg.Network

	// The range's last header before anything else, compared again at the
	// end: the hash must not change while the range is read.
	ends := []uint64{to}
	if cur != nil && from != to {
		ends = []uint64{from, to}
	}
	hs, err := x.el.Headers(ctx, ends)
	if err != nil {
		return 0, err
	}
	last := hs[len(hs)-1]
	if cur != nil && hs[0].ParentHash != cur.BlockHash {
		// Block from doesn't build on the cursor: the next step's reorg
		// check finds the cursor block orphaned and rewinds.
		return 0, errBranchChanged
	}

	logs, err := x.el.Logs(ctx, p.DepositContract, deposit.EventTopic, from, to)
	if err != nil {
		x.halveSpan()
		return 0, err
	}
	logs = slices.DeleteFunc(logs, func(l execution.Log) bool { return l.Removed })
	slices.SortFunc(logs, func(a, b execution.Log) int {
		return cmp.Or(cmp.Compare(a.BlockNumber, b.BlockNumber), cmp.Compare(a.LogIndex, b.LogIndex))
	})

	events := make([]deposit.Event, len(logs))
	for i, l := range logs {
		if l.BlockNumber < from || l.BlockNumber > to {
			return 0, fmt.Errorf("eth_getLogs %d-%d returned a log from block %d", from, to, l.BlockNumber)
		}
		if events[i], err = deposit.Decode(l.Data); err != nil {
			return 0, fmt.Errorf("block %d log %d: %w", l.BlockNumber, l.LogIndex, err)
		}
	}

	// Both make a call per item, so a range with many deposits can exceed
	// the execution node's rate limit every time it is tried.
	senders, err := x.senders(ctx, logs)
	if err != nil {
		x.halveSpan()
		return 0, err
	}
	if err := x.checkLogBlocks(ctx, logs); err != nil {
		if !errors.Is(err, errBranchChanged) {
			x.halveSpan()
		}
		return 0, err
	}
	valid, err := x.verify(ctx, events)
	if err != nil {
		return 0, err
	}

	again, err := x.el.Headers(ctx, []uint64{to})
	if err != nil {
		return 0, err
	}
	if again[0].Hash != last.Hash {
		return 0, errBranchChanged
	}

	// Keep each (sender, pubkey) pair's first deposit in the range. Pairs
	// stored by earlier ranges are kept by ON CONFLICT DO NOTHING.
	type pair struct {
		from   [20]byte
		pubkey [48]byte
	}
	seen := make(map[pair]bool, len(logs))
	rows := make([]store.Deposit, 0, len(logs))
	for i, l := range logs {
		k := pair{senders[i], events[i].Pubkey}
		if seen[k] {
			continue
		}
		seen[k] = true
		rows = append(rows, store.Deposit{
			BlockNumber:    l.BlockNumber,
			LogIndex:       l.LogIndex,
			TxHash:         l.TxHash,
			From:           senders[i],
			Pubkey:         events[i].Pubkey,
			ValidSignature: valid[i],
		})
	}
	inserted, err := x.st.CommitRange(ctx, cur, rows, x.cursorAt(last))
	if err != nil {
		return 0, err
	}
	x.metrics.indexed.Add(float64(inserted))
	return len(logs), nil
}

// senders returns each log's transaction sender, fetching each
// transaction once.
func (x *Indexer) senders(ctx context.Context, logs []execution.Log) ([][20]byte, error) {
	var hashes [][32]byte
	pos := make(map[[32]byte]int)
	for _, l := range logs {
		if _, ok := pos[l.TxHash]; !ok {
			pos[l.TxHash] = len(hashes)
			hashes = append(hashes, l.TxHash)
		}
	}
	if len(hashes) == 0 {
		return nil, nil
	}
	got, err := x.el.Senders(ctx, hashes)
	if err != nil {
		return nil, err
	}
	if len(got) != len(hashes) {
		return nil, fmt.Errorf("asked for %d senders, got %d", len(hashes), len(got))
	}
	out := make([][20]byte, len(logs))
	for i, l := range logs {
		out[i] = got[pos[l.TxHash]]
	}
	return out, nil
}

// halveSpan makes the next range half as long, in case this one asked for
// too much.
func (x *Indexer) halveSpan() { x.span = max(x.span/2, 1) }

// checkLogBlocks checks that every log's block is canonical: its hash
// equals the canonical header's at that height.
func (x *Indexer) checkLogBlocks(ctx context.Context, logs []execution.Log) error {
	var numbers []uint64
	want := make(map[uint64][32]byte)
	for _, l := range logs {
		if h, ok := want[l.BlockNumber]; ok {
			if h != l.BlockHash {
				return errBranchChanged
			}
			continue
		}
		want[l.BlockNumber] = l.BlockHash
		numbers = append(numbers, l.BlockNumber)
	}
	if len(numbers) == 0 {
		return nil
	}
	hs, err := x.el.Headers(ctx, numbers)
	if err != nil {
		return err
	}
	for _, h := range hs {
		if h.Hash != want[h.Number] {
			return errBranchChanged
		}
	}
	return nil
}

// verify checks every deposit's signature, in parallel.
func (x *Indexer) verify(ctx context.Context, events []deposit.Event) ([]bool, error) {
	valid := make([]bool, len(events))
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.GOMAXPROCS(0))
	for i := range events {
		g.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			valid[i] = events[i].Verify(x.domain)
			return nil
		})
	}
	return valid, g.Wait()
}
