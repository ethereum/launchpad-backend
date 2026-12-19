// Package store holds the Postgres deposit index: the schema migrations,
// the single-row deposit cursor and the first deposit of each
// (sender, pubkey) pair.
//
// Only deposit-indexer writes, including applying migrations. api connects
// with a read-only user. Index writes go through a Writer, which holds the
// indexer lock, so only one indexer writes at a time.
package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Advisory lock IDs. Arbitrary, but fixed: every process must use the same.
const (
	migrateLockID = 0x6c61756e63680001 // "launch" + 1
	indexerLockID = 0x6c61756e63680002
)

// Store is a connection pool to the deposit index database.
type Store struct {
	pool *pgxpool.Pool
}

// Open connects to the database at url and checks the connection. The URL
// may leave the password out and rely on PGPASSWORD. Errors never include
// the URL. maxConns caps the pool; 0 keeps the URL's pool_max_conns, or
// pgx's default.
func Open(ctx context.Context, url string, maxConns int32) (*Store, error) {
	s, err := New(url, maxConns)
	if err != nil {
		return nil, err
	}
	if err := s.pool.Ping(ctx); err != nil {
		s.Close()
		return nil, fmt.Errorf("connect to database %s: %w", s.name(), err)
	}
	return s, nil
}

// New is Open without connecting: connections are made as queries need
// them. api uses it so that it starts, and serves everything else, while
// Postgres is unreachable.
func New(url string, maxConns int32) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		// pgx's parse errors can quote the URL, password included.
		return nil, errors.New("parse database-url: invalid connection string")
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
		cfg.MinConns = min(cfg.MinConns, maxConns)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		return nil, fmt.Errorf("open database pool for %s/%s: %w", cfg.ConnConfig.Host, cfg.ConnConfig.Database, err)
	}
	return &Store{pool: pool}, nil
}

// name is the database's host and name, for errors.
func (s *Store) name() string {
	c := s.pool.Config().ConnConfig
	return c.Host + "/" + c.Database
}

// Close closes the pool.
func (s *Store) Close() { s.pool.Close() }

// LatestVersion is the newest embedded migration's version, from its
// NNNN_ file name prefix.
func LatestVersion() (int64, error) {
	entries, err := fs.ReadDir(migrationsFS(), ".")
	if err != nil {
		return 0, err
	}
	var latest int64
	for _, e := range entries {
		v, err := goose.NumericComponent(e.Name())
		if err != nil {
			return 0, fmt.Errorf("migration %s: %w", e.Name(), err)
		}
		latest = max(latest, v)
	}
	if latest == 0 {
		return 0, errors.New("no embedded migrations")
	}
	return latest, nil
}

// Migrate applies any embedded migrations the database lacks, each in its
// own transaction, under a Postgres advisory lock so concurrent starts
// serialise. It refuses a database newer than this binary.
func (s *Store) Migrate(ctx context.Context, log *slog.Logger) error {
	// Retry every second, for up to 10 minutes, while another process migrates.
	locker, err := lock.NewPostgresSessionLocker(lock.WithLockID(migrateLockID), lock.WithLockTimeout(1, 600))
	if err != nil {
		return err
	}
	db := stdlib.OpenDBFromPool(s.pool)
	defer func() { _ = db.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, db, migrationsFS(), goose.WithSessionLocker(locker))
	if err != nil {
		return fmt.Errorf("load migrations: %w", err)
	}
	latest, err := LatestVersion()
	if err != nil {
		return err
	}
	current, err := p.GetDBVersion(ctx)
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if current > latest {
		return fmt.Errorf("database schema version %d is newer than this binary's %d: refusing to run", current, latest)
	}
	results, err := p.Up(ctx)
	if err != nil {
		return fmt.Errorf("apply migrations: %w", err)
	}
	for _, r := range results {
		log.Info("applied migration", "version", r.Source.Version, "duration", r.Duration)
	}
	log.Info("database schema up to date", "version", latest)
	return nil
}

// ErrSchemaMismatch is returned by CheckSchema when the database's schema
// version isn't this binary's newest migration.
var ErrSchemaMismatch = errors.New("database schema version does not match this binary")

// CheckSchema returns nil if the database is at this binary's newest
// migration, ErrSchemaMismatch (wrapped) if it is behind or ahead, or the
// database error. It only reads, so api's read-only user can run it.
func (s *Store) CheckSchema(ctx context.Context) error {
	latest, err := LatestVersion()
	if err != nil {
		return err
	}
	var current *int64
	err = s.pool.QueryRow(ctx, `SELECT max(version_id) FROM goose_db_version WHERE is_applied`).Scan(&current)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" { // undefined_table: never migrated
		return fmt.Errorf("%w: not migrated yet, want version %d", ErrSchemaMismatch, latest)
	}
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if current == nil || *current != latest {
		v := "none"
		if current != nil {
			v = strconv.FormatInt(*current, 10)
		}
		return fmt.Errorf("%w: database is at %s, want %d", ErrSchemaMismatch, v, latest)
	}
	return nil
}

// migrationsFS is the embedded migrations directory, as goose expects it.
func migrationsFS() fs.FS {
	sub, err := fs.Sub(migrations, "migrations")
	if err != nil {
		panic(err) // a fixed, embedded path
	}
	return sub
}

// Cursor is how far the index has been built, and for which chain: every
// block up to BlockNumber has been indexed.
type Cursor struct {
	ChainID     uint64
	Contract    [20]byte
	BlockNumber uint64
	BlockHash   [32]byte
	BlockTime   uint64 // unix seconds
}

// Cursor returns the cursor, or nil if nothing has been indexed yet.
func (s *Store) Cursor(ctx context.Context) (*Cursor, error) {
	return readCursor(ctx, s.pool)
}

// Cursor is Store.Cursor, read on the writer's session.
func (w *Writer) Cursor(ctx context.Context) (*Cursor, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return readCursor(ctx, w.conn)
}

func readCursor(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (*Cursor, error) {
	var (
		c                Cursor
		chainID, num, ts int64
		contract, hash   []byte
	)
	err := q.QueryRow(ctx,
		`SELECT chain_id, contract_address, block_number, block_hash, block_ts FROM deposit_cursor`,
	).Scan(&chainID, &contract, &num, &hash, &ts)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read deposit cursor: %w", err)
	}
	c.ChainID, c.BlockNumber, c.BlockTime = uint64(chainID), uint64(num), uint64(ts) //nolint:gosec // CHECKed non-negative by construction
	copy(c.Contract[:], contract)
	copy(c.BlockHash[:], hash)
	return &c, nil
}

// Deposit is the row kept for a sender's first deposit of a pubkey.
type Deposit struct {
	BlockNumber    uint64
	LogIndex       uint32
	TxHash         [32]byte
	From           [20]byte
	Pubkey         [48]byte
	ValidSignature bool
}

// ErrCursorMoved is returned when the stored cursor is not the one a write
// started from: another writer moved it, or it is for another chain or
// contract. Nothing is written; read the cursor again.
var ErrCursorMoved = errors.New("deposit cursor is not the one this write started from")

// CommitRange inserts a range's deposits and moves the cursor from `from`
// to the range's last block, in one transaction. from is the cursor the
// range was built on, nil if nothing was indexed yet: if the stored cursor
// is anything else, CommitRange writes nothing and returns ErrCursorMoved.
// Deposits must be in ascending (block, log index) order. A (sender,
// pubkey) pair already stored keeps its earlier row. It returns how many
// rows it inserted.
func (w *Writer) CommitRange(ctx context.Context, from *Cursor, deposits []Deposit, to Cursor) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var inserted int64
	err := pgx.BeginFunc(ctx, w.conn, func(tx pgx.Tx) error {
		if err := moveCursor(ctx, tx, from, to); err != nil {
			return err
		}
		if len(deposits) > 0 {
			batch := &pgx.Batch{}
			for _, d := range deposits {
				batch.Queue(`INSERT INTO deposits (block_number, log_index, tx_hash, from_address, pubkey, valid_signature)
					VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
					int64(d.BlockNumber), int32(d.LogIndex), d.TxHash[:], d.From[:], d.Pubkey[:], d.ValidSignature, //nolint:gosec // block numbers and log indices fit
				).Exec(func(ct pgconn.CommandTag) error {
					inserted += ct.RowsAffected()
					return nil
				})
			}
			if err := tx.SendBatch(ctx, batch).Close(); err != nil {
				return fmt.Errorf("insert deposits: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return int(inserted), nil
}

// Rewind deletes every deposit above to.BlockNumber and moves the cursor
// back from `from` to it, in one transaction. Used after a reorg. Like
// CommitRange, it returns ErrCursorMoved if the stored cursor isn't from.
func (w *Writer) Rewind(ctx context.Context, from, to Cursor) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return pgx.BeginFunc(ctx, w.conn, func(tx pgx.Tx) error {
		if err := moveCursor(ctx, tx, &from, to); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM deposits WHERE block_number > $1`, int64(to.BlockNumber)); err != nil { //nolint:gosec // block numbers fit
			return fmt.Errorf("delete rewound deposits: %w", err)
		}
		return nil
	})
}

// moveCursor moves the cursor from `from` (nil: no cursor yet) to `to`,
// or returns ErrCursorMoved if the stored cursor isn't from. The chain and
// contract never change.
func moveCursor(ctx context.Context, tx pgx.Tx, from *Cursor, to Cursor) error {
	var (
		tag pgconn.CommandTag
		err error
	)
	if from == nil {
		tag, err = tx.Exec(ctx, `
			INSERT INTO deposit_cursor (chain_id, contract_address, block_number, block_hash, block_ts)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (id) DO NOTHING`,
			int64(to.ChainID), to.Contract[:], int64(to.BlockNumber), to.BlockHash[:], int64(to.BlockTime)) //nolint:gosec // chain IDs, block numbers and times fit
	} else {
		if to.ChainID != from.ChainID || to.Contract != from.Contract {
			return errors.New("write deposit cursor: cannot move it to another chain or contract")
		}
		tag, err = tx.Exec(ctx, `
			UPDATE deposit_cursor
			SET block_number = $1, block_hash = $2, block_ts = $3, updated_at = now()
			WHERE chain_id = $4 AND contract_address = $5 AND block_number = $6 AND block_hash = $7`,
			int64(to.BlockNumber), to.BlockHash[:], int64(to.BlockTime), //nolint:gosec // block numbers and times fit
			int64(from.ChainID), from.Contract[:], int64(from.BlockNumber), from.BlockHash[:]) //nolint:gosec // chain IDs and block numbers fit
	}
	if err != nil {
		return fmt.Errorf("write deposit cursor: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrCursorMoved
	}
	return nil
}

// SenderDeposit is a pubkey a sender deposited for, and whether the
// sender's first deposit of it had a valid signature.
type SenderDeposit struct {
	Pubkey         [48]byte
	ValidSignature bool
}

// DepositsBySender returns one page of the pubkeys from deposited for, in
// first-deposit order. It is one index-only scan of
// deposits_sender_order_idx.
func (s *Store) DepositsBySender(ctx context.Context, from [20]byte, limit, offset int) ([]SenderDeposit, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT pubkey, valid_signature
		FROM deposits
		WHERE from_address = $1
		ORDER BY block_number, log_index
		LIMIT $2 OFFSET $3`, from[:], limit, offset)
	if err != nil {
		return nil, fmt.Errorf("read deposits by sender: %w", err)
	}
	out, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (SenderDeposit, error) {
		var (
			d  SenderDeposit
			pk []byte
		)
		if err := row.Scan(&pk, &d.ValidSignature); err != nil {
			return d, err
		}
		copy(d.Pubkey[:], pk) // CHECKed to be 48 bytes
		return d, nil
	})
	if err != nil {
		return nil, fmt.Errorf("read deposits by sender: %w", err)
	}
	return out, nil
}

// Analyze refreshes the query planner's statistics for the deposits table.
// It needs the table's owner, the indexer's user.
func (w *Writer) Analyze(ctx context.Context) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := w.conn.Exec(ctx, `ANALYZE deposits`); err != nil {
		return fmt.Errorf("analyze deposits: %w", err)
	}
	return nil
}

// Writer is the one indexer allowed to write: its database session holds
// the indexer lock, and every write goes through that session. If the
// session ends, the lock goes with it and the writer's next write fails, so
// an indexer that lost the lock to another can't write after it.
type Writer struct {
	mu   sync.Mutex // a connection runs one statement at a time
	conn *pgxpool.Conn
}

// LockIndexer waits for the indexer lock and returns the Writer holding
// it. With idleTimeout > 0, Postgres ends the session, releasing the lock,
// once it has been idle that long: a vanished indexer (e.g. its host went
// down) frees the lock in idleTimeout, not when TCP keepalives give up.
// Run KeepAlive to stop a live writer from timing out.
func (s *Store) LockIndexer(ctx context.Context, idleTimeout time.Duration) (*Writer, error) {
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire connection for indexer lock: %w", err)
	}
	w := &Writer{conn: conn}
	// Waiting for the lock is not idle: the timeout applies once it is held.
	if _, err := conn.Exec(ctx, `SELECT set_config('idle_session_timeout', $1, false)`,
		strconv.FormatInt(idleTimeout.Milliseconds(), 10)); err != nil {
		w.Release()
		return nil, fmt.Errorf("set indexer session timeout: %w", err)
	}
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock($1)`, int64(indexerLockID)); err != nil {
		w.Release()
		return nil, fmt.Errorf("take indexer lock: %w", err)
	}
	return w, nil
}

// KeepAlive pings the writer's session every interval, which must be well
// under the idle timeout, until ctx is done. It returns an error as soon as
// a ping fails: the session, and so the lock, may be gone, and the indexer
// must stop.
func (w *Writer) KeepAlive(ctx context.Context, interval time.Duration) error {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		w.mu.Lock()
		err := w.conn.Ping(ctx)
		w.mu.Unlock()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("indexer database session lost: %w", err)
		}
	}
}

// Release drops the lock and closes the session, which carries the idle
// timeout and must not go back to the pool.
func (w *Writer) Release() {
	w.mu.Lock()
	defer w.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = w.conn.Conn().Close(ctx) // ends the session, and the lock with it
	w.conn.Release()
}
