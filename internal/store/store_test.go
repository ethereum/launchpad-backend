package store

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// testStore returns a Store on a new, empty database, dropped when the
// test ends. LAUNCHPAD_TEST_DATABASE_URL must name a user that can create
// databases, e.g. the local Compose Postgres superuser:
//
//	postgres://postgres:$POSTGRES_PASSWORD@localhost:5432/postgres?sslmode=disable
func testStore(t *testing.T) (*Store, string) {
	t.Helper()
	admin := os.Getenv("LAUNCHPAD_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("LAUNCHPAD_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatalf("connect to test database: %v", err)
	}
	name := fmt.Sprintf("launchpad_test_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = conn.Exec(context.Background(), "DROP DATABASE "+name+" WITH (FORCE)")
		_ = conn.Close(context.Background())
	})
	u, err := url.Parse(admin)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	s := open(t, u.String())
	return s, u.String()
}

func open(t *testing.T, dsn string) *Store {
	t.Helper()
	s, err := Open(context.Background(), dsn, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

var discard = slog.New(slog.DiscardHandler)

func migrated(t *testing.T) *Store {
	t.Helper()
	s, _ := testStore(t)
	if err := s.Migrate(context.Background(), discard); err != nil {
		t.Fatal(err)
	}
	return s
}

// writer takes the indexer lock with no idle timeout.
func writer(t *testing.T, s *Store) *Writer {
	t.Helper()
	w, err := s.LockIndexer(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.Release)
	return w
}

func version(t *testing.T, s *Store) int64 {
	t.Helper()
	var v int64
	if err := s.pool.QueryRow(context.Background(),
		`SELECT max(version_id) FROM goose_db_version WHERE is_applied`).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestMigrateFreshThenUpToDate(t *testing.T) {
	s := migrated(t)
	latest, err := LatestVersion()
	if err != nil {
		t.Fatal(err)
	}
	if latest != 1 || version(t, s) != latest {
		t.Fatalf("latest %d, database at %d", latest, version(t, s))
	}
	// A second run changes nothing.
	if err := s.Migrate(context.Background(), discard); err != nil {
		t.Fatal(err)
	}
	if version(t, s) != latest {
		t.Errorf("version %d after re-run", version(t, s))
	}
}

func TestMigrateConcurrently(t *testing.T) {
	_, dsn := testStore(t)
	var wg sync.WaitGroup
	errs := make([]error, 4)
	for i := range errs {
		s := open(t, dsn)
		wg.Go(func() { errs[i] = s.Migrate(context.Background(), discard) })
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("migrator %d: %v", i, err)
		}
	}
	if v := version(t, open(t, dsn)); v != 1 {
		t.Errorf("version %d", v)
	}
}

func TestMigrateRefusesNewerDatabase(t *testing.T) {
	s := migrated(t)
	if _, err := s.pool.Exec(context.Background(),
		`INSERT INTO goose_db_version (version_id, is_applied) VALUES (99, true)`); err != nil {
		t.Fatal(err)
	}
	err := s.Migrate(context.Background(), discard)
	if err == nil || !strings.Contains(err.Error(), "newer than this binary") {
		t.Errorf("error %v, want a refusal", err)
	}
}

// hash32 is a distinct 32-byte value per n.
func hash32(n uint64) [32]byte {
	var h [32]byte
	binary.BigEndian.PutUint64(h[24:], n)
	return h
}

func cursorAt(block uint64) Cursor {
	return Cursor{ChainID: 1, Contract: [20]byte{0x01}, BlockNumber: block, BlockHash: hash32(block), BlockTime: 1000 + block}
}

func dep(block uint64, logIndex uint32, from, pubkey byte, valid bool) Deposit {
	return Deposit{BlockNumber: block, LogIndex: logIndex, TxHash: hash32(block<<32 | uint64(logIndex)),
		From: [20]byte{from}, Pubkey: [48]byte{pubkey}, ValidSignature: valid}
}

type row struct {
	block uint64
	from  byte
	key   byte
	valid bool
}

func rows(t *testing.T, s *Store) []row {
	t.Helper()
	r, err := s.pool.Query(context.Background(),
		`SELECT block_number, from_address, pubkey, valid_signature FROM deposits ORDER BY block_number, log_index`)
	if err != nil {
		t.Fatal(err)
	}
	var out []row
	for r.Next() {
		var x row
		var from, key []byte
		if err := r.Scan(&x.block, &from, &key, &x.valid); err != nil {
			t.Fatal(err)
		}
		x.from, x.key = from[0], key[0]
		out = append(out, x)
	}
	return out
}

func TestCommitRangeKeepsFirstDepositAndIsIdempotent(t *testing.T) {
	s := migrated(t)
	w := writer(t, s)
	ctx := context.Background()
	if c, err := s.Cursor(ctx); err != nil || c != nil {
		t.Fatalf("cursor before indexing: %+v, %v", c, err)
	}

	first := []Deposit{dep(10, 0, 0xaa, 1, false), dep(10, 1, 0xbb, 1, true)}
	if _, err := w.CommitRange(ctx, nil, first, cursorAt(19)); err != nil {
		t.Fatal(err)
	}
	// Later range: a top-up of (aa, 1) is dropped, a new pair is kept.
	second := []Deposit{dep(25, 0, 0xaa, 1, true), dep(25, 1, 0xaa, 2, true)}
	c19 := cursorAt(19)
	if n, err := w.CommitRange(ctx, &c19, second, cursorAt(29)); err != nil || n != 1 {
		t.Fatalf("second range: inserted %d, %v; want 1 (the top-up is dropped)", n, err)
	}
	// Committing a range again is refused: the cursor has moved past it.
	if _, err := w.CommitRange(ctx, &c19, second, cursorAt(29)); !errors.Is(err, ErrCursorMoved) {
		t.Fatalf("recommit: %v, want ErrCursorMoved", err)
	}

	want := []row{{10, 0xaa, 1, false}, {10, 0xbb, 1, true}, {25, 0xaa, 2, true}}
	if got := rows(t, s); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("rows %v, want %v", got, want)
	}
	c, err := s.Cursor(ctx)
	if err != nil || c == nil || *c != cursorAt(29) {
		t.Errorf("cursor %+v, %v", c, err)
	}
}

func TestCursorRefusesAnotherChain(t *testing.T) {
	s := migrated(t)
	w := writer(t, s)
	ctx := context.Background()
	if _, err := w.CommitRange(ctx, nil, nil, cursorAt(5)); err != nil {
		t.Fatal(err)
	}
	c5 := cursorAt(5)
	other := cursorAt(6)
	other.ChainID = 560048
	if _, err := w.CommitRange(ctx, &c5, nil, other); err == nil {
		t.Error("cursor moved to another chain")
	}
	other = cursorAt(4)
	other.Contract = [20]byte{0x02}
	if err := w.Rewind(ctx, c5, other); err == nil {
		t.Error("cursor moved to another contract")
	}
	// A cursor for another chain is never the one a write started from.
	from := cursorAt(5)
	from.ChainID = 560048
	to := cursorAt(6)
	to.ChainID = 560048
	if _, err := w.CommitRange(ctx, &from, nil, to); !errors.Is(err, ErrCursorMoved) {
		t.Errorf("commit from another chain's cursor: %v", err)
	}
	if _, err := w.CommitRange(ctx, nil, nil, to); !errors.Is(err, ErrCursorMoved) {
		t.Errorf("first commit over an existing cursor: %v", err)
	}
	if c, _ := s.Cursor(ctx); c == nil || *c != cursorAt(5) {
		t.Errorf("cursor changed: %+v", c)
	}
}

func TestRewind(t *testing.T) {
	s := migrated(t)
	w := writer(t, s)
	ctx := context.Background()
	if _, err := w.CommitRange(ctx, nil, []Deposit{dep(10, 0, 0xaa, 1, true), dep(20, 0, 0xaa, 2, true), dep(30, 0, 0xaa, 3, true)}, cursorAt(30)); err != nil {
		t.Fatal(err)
	}
	// A rewind from a stale cursor is refused and deletes nothing.
	if err := w.Rewind(ctx, cursorAt(29), cursorAt(20)); !errors.Is(err, ErrCursorMoved) {
		t.Fatalf("stale rewind: %v, want ErrCursorMoved", err)
	}
	if err := w.Rewind(ctx, cursorAt(30), cursorAt(20)); err != nil {
		t.Fatal(err)
	}
	want := []row{{10, 0xaa, 1, true}, {20, 0xaa, 2, true}}
	if got := rows(t, s); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("rows %v, want %v", got, want)
	}
	if c, _ := s.Cursor(ctx); c == nil || *c != cursorAt(20) {
		t.Errorf("cursor %+v", c)
	}
}

func TestLockIndexerIsExclusive(t *testing.T) {
	_, dsn := testStore(t)
	a, b := open(t, dsn), open(t, dsn)
	w, err := a.LockIndexer(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := b.LockIndexer(ctx, 0); err == nil {
		t.Fatal("second indexer took the lock while the first held it")
	}
	w.Release()
	w2, err := b.LockIndexer(context.Background(), 0)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	w2.Release()
}

// A silent indexer (here: one that never pings) loses the lock after the
// idle timeout, a standby takes it, and the silent one can no longer write.
func TestIdleWriterLosesLockAndCannotWrite(t *testing.T) {
	_, dsn := testStore(t)
	a, b := open(t, dsn), open(t, dsn)
	if err := a.Migrate(context.Background(), discard); err != nil {
		t.Fatal(err)
	}
	silent, err := a.LockIndexer(context.Background(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Release()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	standby, err := b.LockIndexer(ctx, 0)
	if err != nil {
		t.Fatalf("standby never took the lock: %v", err)
	}
	defer standby.Release()
	if _, err := silent.CommitRange(ctx, nil, nil, cursorAt(1)); err == nil {
		t.Fatal("writer that lost the lock committed")
	}
	if _, err := standby.CommitRange(ctx, nil, nil, cursorAt(1)); err != nil {
		t.Fatalf("standby commit: %v", err)
	}
}

// A writer that pings keeps the lock past the idle timeout.
func TestKeepAliveHoldsLock(t *testing.T) {
	_, dsn := testStore(t)
	a, b := open(t, dsn), open(t, dsn)
	if err := a.Migrate(context.Background(), discard); err != nil {
		t.Fatal(err)
	}
	w, err := a.LockIndexer(context.Background(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Release()
	kaCtx, stop := context.WithCancel(context.Background())
	kaErr := make(chan error, 1)
	go func() { kaErr <- w.KeepAlive(kaCtx, 250*time.Millisecond) }()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := b.LockIndexer(ctx, 0); err == nil {
		t.Fatal("standby took the lock from a live writer")
	}
	if _, err := w.CommitRange(context.Background(), nil, nil, cursorAt(1)); err != nil {
		t.Fatalf("live writer commit: %v", err)
	}
	stop()
	if err := <-kaErr; err != nil {
		t.Errorf("KeepAlive: %v", err)
	}
}

// KeepAlive reports a session ended from outside.
func TestKeepAliveReportsLostSession(t *testing.T) {
	s, _ := testStore(t)
	w, err := s.LockIndexer(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Release()
	pid := w.conn.Conn().PgConn().PID()
	if _, err := s.pool.Exec(context.Background(), `SELECT pg_terminate_backend($1)`, pid); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := w.KeepAlive(ctx, 50*time.Millisecond); err == nil || ctx.Err() != nil {
		t.Errorf("KeepAlive %v after the session ended", err)
	}
}

func TestOpenErrorHidesPassword(t *testing.T) {
	_, err := Open(context.Background(), "postgres://u:hunter2@127.0.0.1:1/db?connect_timeout=1&sslmode=disable", 0)
	if err == nil {
		t.Fatal("connected to a closed port")
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Errorf("error leaks the password: %v", err)
	}
	_, err = Open(context.Background(), "postgres://u:hunter2@%zz", 0)
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("parse error %v", err)
	}
}

// The deposit indexer's smallest pool: the indexer lock holds one
// connection for the whole run, and migrating and committing need another.
func TestTwoConnectionsAreEnoughForTheIndexer(t *testing.T) {
	_, dsn := testStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := Open(ctx, dsn, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := s.pool.Config().MaxConns; got != 2 {
		t.Fatalf("MaxConns %d, want 2", got)
	}
	if err := s.Migrate(ctx, discard); err != nil {
		t.Fatal(err)
	}
	w, err := s.LockIndexer(ctx, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Release()
	if _, err := w.CommitRange(ctx, nil, []Deposit{dep(1, 0, 1, 1, true)}, cursorAt(1)); err != nil {
		t.Fatal(err)
	}
	if err := w.Analyze(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Cursor(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestOpenKeepsURLPoolSizeByDefault(t *testing.T) {
	_, dsn := testStore(t)
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	s := open(t, dsn+sep+"pool_max_conns=3")
	if got := s.pool.Config().MaxConns; got != 3 {
		t.Errorf("MaxConns %d, want the URL's 3", got)
	}
}

func TestCheckSchema(t *testing.T) {
	s, _ := testStore(t)
	ctx := context.Background()
	if err := s.CheckSchema(ctx); !errors.Is(err, ErrSchemaMismatch) {
		t.Errorf("before migrating: %v, want ErrSchemaMismatch", err)
	}
	if err := s.Migrate(ctx, discard); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSchema(ctx); err != nil {
		t.Errorf("after migrating: %v", err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO goose_db_version (version_id, is_applied) VALUES (99, true)`); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckSchema(ctx); !errors.Is(err, ErrSchemaMismatch) {
		t.Errorf("newer database: %v, want ErrSchemaMismatch", err)
	}
}

func TestDepositsBySender(t *testing.T) {
	s := migrated(t)
	w := writer(t, s)
	ctx := context.Background()
	// Sender aa: pubkeys 3, 1, 2 in chain order; sender bb: pubkey 9.
	if _, err := w.CommitRange(ctx, nil, []Deposit{
		dep(10, 4, 0xaa, 3, true), dep(10, 7, 0xbb, 9, true), dep(11, 0, 0xaa, 1, false), dep(12, 2, 0xaa, 2, true),
	}, cursorAt(12)); err != nil {
		t.Fatal(err)
	}
	pubkeys := func(ds []SenderDeposit) []int {
		var out []int
		for _, d := range ds {
			out = append(out, int(d.Pubkey[0]))
		}
		return out
	}
	var aa [20]byte
	aa[0] = 0xaa
	all, err := s.DepositsBySender(ctx, aa, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := pubkeys(all); fmt.Sprint(got) != "[3 1 2]" || all[1].ValidSignature {
		t.Errorf("all: pubkeys %v, deposits %+v", got, all)
	}
	page, err := s.DepositsBySender(ctx, aa, 1, 1)
	if err != nil || fmt.Sprint(pubkeys(page)) != "[1]" {
		t.Errorf("page: %v, %v", pubkeys(page), err)
	}
	past, err := s.DepositsBySender(ctx, aa, 100, 3)
	if err != nil || len(past) != 0 {
		t.Errorf("offset past the end: %v, %v", past, err)
	}
	var none [20]byte
	none[0] = 0xcc
	if ds, err := s.DepositsBySender(ctx, none, 100, 0); err != nil || len(ds) != 0 {
		t.Errorf("unknown sender: %v, %v", ds, err)
	}
}

// New doesn't connect: api starts while Postgres is down, and its queries
// fail until it is up.
func TestNewDoesNotConnect(t *testing.T) {
	s, err := New("postgres://u:hunter2@127.0.0.1:1/db?connect_timeout=1&sslmode=disable", 2)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	err = s.CheckSchema(context.Background())
	if err == nil || errors.Is(err, ErrSchemaMismatch) || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("CheckSchema with no database: %v", err)
	}
}
