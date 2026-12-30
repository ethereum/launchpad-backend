package depositindexer

import (
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ethereum/go-ethereum/accounts/abi"

	"github.com/ethereum/launchpad-backend/internal/execution"
	"github.com/ethereum/launchpad-backend/internal/network"
	"github.com/ethereum/launchpad-backend/internal/store"
)

// Real Mainnet deposits: the first signature is valid, the second not.
var (
	validDeposit = vector{
		pubkey:    "8f112b6d59bc0f0d61d5b15094334c706bce48793b53a03aa7b1f1ba2d73c350f3543aa580a48968fe4760f4692a31f9",
		creds:     "010000000000000000000000b266274f55e784689e97b7e363b0666d92e6305b",
		amount:    32000000000,
		signature: "a418fd0afa8cb2ee681367d20d99d7fba834623a8ddea00684d6069e262f31bda73624de53589d1ca824e3e32eb49d710a346d9c055d93599e90196e370f3e002aa442707d9d254a0b31a6899f5fb1cd38bd1267a92f0735183bbba340e04b71",
	}
	invalidDeposit = vector{
		pubkey:    "b6adf35fa84801487a2227abe46632f22457a0876782699913e7fe3311a33935a40dcc97ce8d15e7da4e3f5c53c1d322",
		creds:     "010000000000000000000000afbade80db461759051afd29efb5144119adfea0",
		amount:    1000000000,
		signature: "b9053e096a452476966068586f779fb28fbee4be33b66b5fdd90ebec00224233cf1735be8d1e9fd60bbf5cd37c4bf306037ed5092d660f51ca746c0d907b02221a92be0e8f0dc1c2a4b86b7817c4ea9f3aee5801dec4bdefb2f7e055b3af5302",
	}
)

type vector struct {
	pubkey, creds, signature string
	amount                   uint64
}

var eventArgs = func() abi.Arguments {
	b, _ := abi.NewType("bytes", "", nil)
	return abi.Arguments{{Type: b}, {Type: b}, {Type: b}, {Type: b}, {Type: b}}
}()

func (v vector) data(t *testing.T) []byte {
	t.Helper()
	un := func(s string) []byte { b, _ := hex.DecodeString(s); return b }
	le := func(n uint64) []byte { b := make([]byte, 8); binary.LittleEndian.PutUint64(b, n); return b }
	d, err := eventArgs.Pack(un(v.pubkey), un(v.creds), le(v.amount), un(v.signature), le(0))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// fakeChain is an execution chain whose blocks can be replaced to
// simulate a reorg. Block hashes are {branch, number}.
type fakeChain struct {
	mu      sync.Mutex
	chainID uint64
	head    uint64
	branch  map[uint64]byte // branch byte of each block; default 0
	logs    map[uint64][]fakeLog
	// failLogsAbove makes eth_getLogs fail for ranges wider than this.
	failLogsAbove uint64
	// failSendersAbove and failHeadersAbove do the same for requests for
	// more items than this, like a rate limit.
	failSendersAbove, failHeadersAbove int
	// afterLogs runs once after the next eth_getLogs, to change the chain
	// mid-range.
	afterLogs func()
	logCalls  [][2]uint64
	// senders outlives reorgs: a node can still serve a transaction whose
	// block was orphaned, e.g. once it is re-included.
	senders map[[32]byte][20]byte
}

type fakeLog struct {
	data []byte
	tx   [32]byte
}

func newChain(head uint64) *fakeChain {
	return &fakeChain{chainID: 1, head: head, branch: map[uint64]byte{}, logs: map[uint64][]fakeLog{}, senders: map[[32]byte][20]byte{}}
}

func (c *fakeChain) hash(n uint64) [32]byte {
	var h [32]byte
	h[0] = c.branch[n]
	binary.BigEndian.PutUint64(h[24:], n)
	return h
}

func (c *fakeChain) addDeposit(t *testing.T, block uint64, v vector, sender byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tx := [32]byte{0xee, c.branch[block]}
	binary.BigEndian.PutUint64(tx[8:], block)
	binary.BigEndian.PutUint64(tx[16:], uint64(len(c.logs[block])))
	c.logs[block] = append(c.logs[block], fakeLog{data: v.data(t), tx: tx})
	c.senders[tx] = [20]byte{sender}
}

// reorg replaces blocks from n upwards with a new branch with no deposits.
func (c *fakeChain) reorg(n uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for b := n; b <= c.head+100; b++ {
		c.branch[b]++
		delete(c.logs, b)
	}
}

func (c *fakeChain) ChainID(context.Context) (uint64, error) { return c.chainID, nil }

func (c *fakeChain) BlockNumber(context.Context) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.head, nil
}

func (c *fakeChain) Headers(_ context.Context, numbers []uint64) ([]execution.Header, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failHeadersAbove > 0 && len(numbers) > c.failHeadersAbove {
		return nil, errors.New("rate-limit exceeded")
	}
	out := make([]execution.Header, len(numbers))
	for i, n := range numbers {
		if n > c.head {
			return nil, fmt.Errorf("no block %d", n)
		}
		out[i] = execution.Header{Number: n, Hash: c.hash(n), Time: 1000 + n}
		if n > 0 {
			out[i].ParentHash = c.hash(n - 1)
		}
	}
	return out, nil
}

func (c *fakeChain) Logs(_ context.Context, _ [20]byte, _ [32]byte, from, to uint64) ([]execution.Log, error) {
	c.mu.Lock()
	c.logCalls = append(c.logCalls, [2]uint64{from, to})
	if c.failLogsAbove > 0 && to-from+1 > c.failLogsAbove {
		c.mu.Unlock()
		return nil, errors.New("query returned more than 10000 results")
	}
	var out []execution.Log
	for b := from; b <= to; b++ {
		for i, l := range c.logs[b] {
			out = append(out, execution.Log{BlockNumber: b, BlockHash: c.hash(b), TxHash: l.tx, LogIndex: uint32(i), Data: l.data})
		}
	}
	hook := c.afterLogs
	c.afterLogs = nil
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	return out, nil
}

func (c *fakeChain) Senders(_ context.Context, txs [][32]byte) ([][20]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failSendersAbove > 0 && len(txs) > c.failSendersAbove {
		return nil, errors.New("rate-limit exceeded")
	}
	out := make([][20]byte, len(txs))
	for i, tx := range txs {
		from, ok := c.senders[tx]
		if !ok {
			return nil, fmt.Errorf("unknown tx %x", tx)
		}
		out[i] = from
	}
	return out, nil
}

// fakeStore keeps rows like the real one: first (sender, pubkey) wins.
type fakeStore struct {
	cursor   *store.Cursor
	rows     []store.Deposit
	analyzed int // Analyze calls
}

func (s *fakeStore) Analyze(context.Context) error {
	s.analyzed++
	return nil
}

func (s *fakeStore) Cursor(context.Context) (*store.Cursor, error) {
	if s.cursor == nil {
		return nil, nil
	}
	c := *s.cursor
	return &c, nil
}

// moved reports whether the stored cursor isn't from, as the real store's
// conditional write does.
func (s *fakeStore) moved(from *store.Cursor) bool {
	if from == nil || s.cursor == nil {
		return (from == nil) != (s.cursor == nil)
	}
	return *from != *s.cursor
}

func (s *fakeStore) CommitRange(_ context.Context, from *store.Cursor, ds []store.Deposit, to store.Cursor) (int, error) {
	if s.moved(from) {
		return 0, store.ErrCursorMoved
	}
	inserted := 0
	for _, d := range ds {
		if !slices.ContainsFunc(s.rows, func(r store.Deposit) bool {
			return (r.From == d.From && r.Pubkey == d.Pubkey) || (r.BlockNumber == d.BlockNumber && r.LogIndex == d.LogIndex)
		}) {
			s.rows = append(s.rows, d)
			inserted++
		}
	}
	slices.SortFunc(s.rows, func(a, b store.Deposit) int {
		return cmp.Or(cmp.Compare(a.BlockNumber, b.BlockNumber), cmp.Compare(a.LogIndex, b.LogIndex))
	})
	s.cursor = &to
	return inserted, nil
}

func (s *fakeStore) Rewind(_ context.Context, from, to store.Cursor) error {
	if s.moved(&from) {
		return store.ErrCursorMoved
	}
	s.rows = slices.DeleteFunc(s.rows, func(r store.Deposit) bool { return r.BlockNumber > to.BlockNumber })
	s.cursor = &to
	return nil
}

func testIndexer(c *fakeChain, st *fakeStore, logRange uint64) *Indexer {
	return New(c, st, Config{
		Network:       network.Presets["mainnet"],
		Confirmations: 2,
		Rewind:        8,
		LogRange:      logRange,
		PollInterval:  time.Millisecond,
	}, slog.New(slog.DiscardHandler))
}

// steps runs the indexer until it stops making progress, allowing for
// retried steps.
func steps(t *testing.T, x *Indexer) {
	t.Helper()
	idle := 0
	for i := 0; i < 1000; i++ {
		progressed, err := x.step(context.Background())
		var fatal *fatalError
		if errors.As(err, &fatal) {
			t.Fatal(err)
		}
		if err == nil && !progressed {
			idle++
			if idle == 2 {
				return
			}
			continue
		}
		idle = 0
	}
	t.Fatal("indexer never caught up")
}

type got struct {
	block  uint64
	sender byte
	key    string
	valid  bool
}

func summarize(rows []store.Deposit) []got {
	out := make([]got, len(rows))
	for i, r := range rows {
		out[i] = got{r.BlockNumber, r.From[0], hex.EncodeToString(r.Pubkey[:2]), r.ValidSignature}
	}
	return out
}

func TestBackfillKeepsFirstDepositsUpToConfirmations(t *testing.T) {
	start := network.Presets["mainnet"].StartBlock
	c := newChain(start + 100)
	c.addDeposit(t, start+5, validDeposit, 0xaa)
	c.addDeposit(t, start+5, validDeposit, 0xaa)  // same pair, same range: dropped
	c.addDeposit(t, start+5, validDeposit, 0xbb)  // other sender: kept
	c.addDeposit(t, start+40, validDeposit, 0xaa) // top-up in a later range: dropped
	c.addDeposit(t, start+41, invalidDeposit, 0xaa)
	c.addDeposit(t, start+99, validDeposit, 0xcc) // within confirmations: not yet
	st := &fakeStore{}
	x := testIndexer(c, st, 10)
	steps(t, x)
	if st.analyzed != 1 {
		t.Errorf("analyzed %d times after the backfill, want 1", st.analyzed)
	}
	// Idle steps at the head don't analyze again.
	for range 3 {
		if _, err := x.step(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if st.analyzed != 1 {
		t.Errorf("analyzed %d times when idle, want 1", st.analyzed)
	}
	// Metrics: 3 rows inserted, cursor at start+98 with head start+100.
	if got := testutil.ToFloat64(x.metrics.indexed); got != 3 {
		t.Errorf("indexed metric %v, want 3", got)
	}
	if got := testutil.ToFloat64(x.metrics.cursorBlock); got != float64(start+98) {
		t.Errorf("cursor block metric %v, want %d", got, start+98)
	}
	if got := testutil.ToFloat64(x.metrics.headLag); got != 2 {
		t.Errorf("head lag metric %v, want 2", got)
	}
	if n := testutil.CollectAndCount(cursorAgeCollector{x.metrics, time.Now}); n != 1 {
		t.Errorf("%d cursor age series, want 1", n)
	}

	want := []got{{start + 5, 0xaa, "8f11", true}, {start + 5, 0xbb, "8f11", true}, {start + 41, 0xaa, "b6ad", false}}
	if fmt.Sprint(summarize(st.rows)) != fmt.Sprint(want) {
		t.Errorf("rows %v\nwant %v", summarize(st.rows), want)
	}
	if st.cursor.BlockNumber != start+98 || st.cursor.BlockHash != c.hash(start+98) || st.cursor.BlockTime != 1000+start+98 {
		t.Errorf("cursor %+v, want block %d", st.cursor, start+98)
	}
	if st.cursor.ChainID != 1 || st.cursor.Contract != network.Presets["mainnet"].DepositContract {
		t.Errorf("cursor chain %+v", st.cursor)
	}

	// Follow: new blocks are indexed as head moves.
	c.mu.Lock()
	c.head += 5
	c.mu.Unlock()
	steps(t, testIndexer(c, st, 10))
	if st.cursor.BlockNumber != start+103 || len(st.rows) != 4 {
		t.Errorf("after follow: cursor %d, %d rows", st.cursor.BlockNumber, len(st.rows))
	}
}

func TestReorgRewindsAndReindexes(t *testing.T) {
	start := network.Presets["mainnet"].StartBlock
	c := newChain(start + 50)
	c.addDeposit(t, start+10, validDeposit, 0xaa)
	c.addDeposit(t, start+45, validDeposit, 0xbb)
	st := &fakeStore{}
	steps(t, testIndexer(c, st, 100))
	if len(st.rows) != 2 {
		t.Fatalf("rows before reorg: %v", summarize(st.rows))
	}

	// Blocks from start+44 are replaced; the new branch has a deposit from
	// another sender instead.
	c.reorg(start + 44)
	c.addDeposit(t, start+46, validDeposit, 0xcc)
	x := testIndexer(c, st, 100)
	steps(t, x)
	if got := testutil.ToFloat64(x.metrics.rewinds); got != 1 {
		t.Errorf("rewinds metric %v, want 1", got)
	}

	want := []got{{start + 10, 0xaa, "8f11", true}, {start + 46, 0xcc, "8f11", true}}
	if fmt.Sprint(summarize(st.rows)) != fmt.Sprint(want) {
		t.Errorf("rows %v\nwant %v", summarize(st.rows), want)
	}
	if st.cursor.BlockHash != c.hash(st.cursor.BlockNumber) {
		t.Errorf("cursor on an orphaned block: %+v", st.cursor)
	}
}

func TestBranchChangeMidRangeIsDiscarded(t *testing.T) {
	start := network.Presets["mainnet"].StartBlock
	c := newChain(start + 30)
	c.addDeposit(t, start+20, validDeposit, 0xaa)
	st := &fakeStore{}
	x := testIndexer(c, st, 100)

	// The chain reorgs after eth_getLogs returned the old branch's logs.
	c.afterLogs = func() { c.reorg(start + 20) }
	_, err := x.step(context.Background())
	if !errors.Is(err, errBranchChanged) {
		t.Fatalf("step error %v, want errBranchChanged", err)
	}
	if st.cursor != nil || len(st.rows) != 0 {
		t.Fatalf("committed a mixed range: cursor %+v rows %v", st.cursor, st.rows)
	}
	steps(t, x)
	if len(st.rows) != 0 || st.cursor.BlockHash != c.hash(start+28) {
		t.Errorf("after retry: rows %v cursor %+v", summarize(st.rows), st.cursor)
	}
}

// Another writer moves the cursor while a range is read: the commit is
// refused, and the next step carries on from the other writer's cursor.
func TestCommitRefusedWhenCursorMoved(t *testing.T) {
	start := network.Presets["mainnet"].StartBlock
	c := newChain(start + 30)
	c.addDeposit(t, start+20, validDeposit, 0xaa)
	st := &fakeStore{}
	x := testIndexer(c, st, 10)
	if _, err := x.step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st.cursor == nil {
		t.Fatal("first range not committed")
	}

	other := x.cursorAt(execution.Header{Number: start + 15, Hash: c.hash(start + 15), Time: 0})
	other.BlockTime = st.cursor.BlockTime
	c.afterLogs = func() { st.cursor = &other }
	if _, err := x.step(context.Background()); !errors.Is(err, store.ErrCursorMoved) {
		t.Fatalf("step error %v, want ErrCursorMoved", err)
	}
	if *st.cursor != other {
		t.Fatalf("cursor overwritten: %+v", st.cursor)
	}
	steps(t, x)
	if st.cursor.BlockHash != c.hash(start+28) || len(st.rows) != 1 {
		t.Errorf("after retry: rows %v cursor %+v", summarize(st.rows), st.cursor)
	}
}

func TestLogsErrorHalvesTheRange(t *testing.T) {
	start := network.Presets["mainnet"].StartBlock
	c := newChain(start + 100)
	c.failLogsAbove = 16
	c.addDeposit(t, start+77, validDeposit, 0xaa)
	st := &fakeStore{}
	x := testIndexer(c, st, 64)
	steps(t, x)
	if len(st.rows) != 1 || st.cursor.BlockNumber != start+98 {
		t.Fatalf("rows %v cursor %+v", summarize(st.rows), st.cursor)
	}
	if got := testutil.ToFloat64(x.metrics.rpcErrors.WithLabelValues("eth_getLogs")); got < 1 {
		t.Errorf("eth_getLogs errors metric %v, want at least 1", got)
	}
	for _, r := range c.logCalls[4:] {
		if r[1]-r[0]+1 > 32 {
			t.Errorf("range %v stayed wider than the node accepts", r)
		}
	}
}

// A range with too many deposits to look up at once is split.
func TestLookupErrorHalvesTheRange(t *testing.T) {
	for name, limit := range map[string]func(*fakeChain){
		"senders": func(c *fakeChain) { c.failSendersAbove = 3 },
		"headers": func(c *fakeChain) { c.failHeadersAbove = 3 },
	} {
		t.Run(name, func(t *testing.T) {
			start := network.Presets["mainnet"].StartBlock
			c := newChain(start + 40)
			limit(c)
			for i := range byte(16) {
				c.addDeposit(t, start+8+uint64(i), validDeposit, i+1)
			}
			st := &fakeStore{}
			steps(t, testIndexer(c, st, 64))
			if len(st.rows) != 16 || st.cursor.BlockNumber != start+38 {
				t.Fatalf("%d rows, cursor %+v; want 16 rows, cursor at %d", len(st.rows), st.cursor, start+38)
			}
		})
	}
}

func TestRunRefusesWrongChain(t *testing.T) {
	c := newChain(100)
	c.chainID = 560048
	err := testIndexer(c, &fakeStore{}, 10).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "chain 560048") {
		t.Errorf("error %v", err)
	}

	c.chainID = 1
	other := &store.Cursor{ChainID: 560048}
	err = testIndexer(c, &fakeStore{cursor: other}, 10).Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "database was indexed for chain 560048") {
		t.Errorf("error %v", err)
	}
}

// A reorg of the cursor block when fewer than Rewind blocks have been
// indexed can't be rewound: it would go below the start block.
func TestReorgBelowStartIsFatal(t *testing.T) {
	start := network.Presets["mainnet"].StartBlock
	c := newChain(start + 20)
	st := &fakeStore{}
	steps(t, testIndexer(c, st, 100))
	c.reorg(start + 15)

	x := testIndexer(c, st, 100)
	x.cfg.Rewind = 64
	err := x.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "below the start block") {
		t.Errorf("error %v", err)
	}
}
