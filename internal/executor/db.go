// SPDX-License-Identifier: AGPL-3.0-or-later

package executor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"
)

// Config tunes the embedded DuckDB and the wrapping *sql.DB pool.
type Config struct {
	// Path is the DuckDB database path. Empty means an in-memory,
	// ephemeral database — the MVP default for stateless gateways and
	// unit tests.
	Path string

	// Harden controls the connection-init SET statements. The security
	// floor is always applied; these override defaults for the tunables.
	Harden HardenConfig

	// AttachHook is invoked on every fresh connection after hardening.
	// The datasource.Registry supplies this; nil means "no catalogs
	// attached" (useful for unit tests).
	AttachHook func(ctx context.Context, conn *sql.Conn) error

	// Pool knobs — pass zero to take the defaults.
	MaxOpen     int
	MaxIdle     int
	ConnMaxIdle time.Duration

	// DefaultStatementTimeout caps a single Execute when the Request
	// does not specify its own. Zero disables (context.Context timeouts
	// still apply).
	DefaultStatementTimeout time.Duration

	Logger *slog.Logger
}

// Defaults for the pool + timeouts. Chosen to match the `internal-executor`
// plan file §4.1.
const (
	DefaultMaxOpen                 = 4
	DefaultMaxIdle                 = 2
	DefaultConnMaxIdle             = 5 * time.Minute
	DefaultDefaultStatementTimeout = 30 * time.Second
)

// Executor wraps a *sql.DB with hardened per-connection init and
// exposes Execute for the queryservice.
type Executor struct {
	cfg Config
	// db is the current DuckDB instance. Rebuild replaces it.
	db  atomic.Pointer[sql.DB]
	log *slog.Logger

	// attachMu orders catalog swaps against query starts. ATTACH and
	// DETACH change the whole instance, so Exclusive holds the write
	// side while it swaps; Execute holds the read side from ensureInit
	// until QueryContext returns. The result is complete by then, so it
	// can be read even when its catalog is detached.
	attachMu sync.RWMutex

	// exclusiveRuns grows before and after each Exclusive fn. A Rebuild
	// that saw it change while it attached drops its new instance: the
	// call may have changed a catalog that the new instance has as before.
	// Two steps, so a fn that runs while Rebuild reads it is seen too.
	exclusiveRuns atomic.Uint64
}

// New opens the embedded DuckDB instance and returns an Executor. A
// warmup Ping is run so any hardening failure surfaces at construction
// rather than on the first user request.
func New(ctx context.Context, cfg Config) (*Executor, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.MaxOpen <= 0 {
		cfg.MaxOpen = DefaultMaxOpen
	}
	if cfg.MaxIdle <= 0 {
		cfg.MaxIdle = DefaultMaxIdle
	}
	if cfg.ConnMaxIdle <= 0 {
		cfg.ConnMaxIdle = DefaultConnMaxIdle
	}
	if cfg.DefaultStatementTimeout <= 0 {
		cfg.DefaultStatementTimeout = DefaultDefaultStatementTimeout
	}

	db, err := openDB(cfg)
	if err != nil {
		return nil, err
	}
	e := &Executor{cfg: cfg, log: cfg.Logger}
	e.db.Store(db)

	// Validate the connection immediately so hardening misconfiguration
	// surfaces during boot rather than at request time.
	if err := e.Ping(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return e, nil
}

// openDB opens a DuckDB instance with the pool settings of cfg. Nothing is
// attached and nothing is hardened yet.
func openDB(cfg Config) (*sql.DB, error) {
	// allow_persistent_secrets must be set at open time, not in the
	// per-connection hardening pass: httpfs initialises the secret
	// manager the moment a driver binds a remote path during attach, and
	// DuckDB refuses to change secret-manager settings after first use.
	// Drivers still create TEMPORARY secrets (the CREATE SECRET default).
	dsn := cfg.Path + "?allow_persistent_secrets=false"
	if strings.Contains(cfg.Path, "?") {
		dsn = cfg.Path + "&allow_persistent_secrets=false"
	}
	if cfg.Harden.ExtensionDirectory != "" {
		dsn += "&extension_directory=" + url.QueryEscape(cfg.Harden.ExtensionDirectory)
	}
	connector, err := duckdb.NewConnector(dsn, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrOpen, err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(cfg.MaxOpen)
	db.SetMaxIdleConns(cfg.MaxIdle)
	db.SetConnMaxIdleTime(cfg.ConnMaxIdle)
	return db, nil
}

// DB returns the current *sql.DB. Rebuild replaces it, so callers that
// keep a handle should use Conn instead.
func (e *Executor) DB() *sql.DB { return e.db.Load() }

// Conn returns a connection of the current instance. The instance is
// already hardened and attached, so the caller needs no init.
func (e *Executor) Conn(ctx context.Context) (*sql.Conn, error) {
	for {
		db := e.db.Load()
		conn, err := db.Conn(ctx)
		// Rebuild closes the old pool right after the swap. A request that
		// read the old pointer just before then asks the new one.
		if err != nil && e.db.Load() != db {
			continue
		}
		return conn, err
	}
}

// readConn returns a connection of the current instance with the read
// side of attachMu held; the caller releases it. The lock is taken after
// the connection, never while waiting for one: with MaxOpen=1 Exclusive
// holds the only connection and waits for the write lock.
func (e *Executor) readConn(ctx context.Context) (*sql.Conn, error) {
	for {
		db := e.db.Load()
		conn, err := db.Conn(ctx)
		if err != nil {
			if e.db.Load() != db {
				continue
			}
			return nil, err
		}
		e.attachMu.RLock()
		if e.db.Load() == db {
			return conn, nil
		}
		// A Rebuild ran while this waited: conn belongs to the old instance.
		e.attachMu.RUnlock()
		_ = conn.Close()
	}
}

// Ping acquires a fresh connection, runs init if needed, and executes
// SELECT 1. Used by the readiness probe and at construction.
func (e *Executor) Ping(ctx context.Context) error {
	conn, err := e.readConn(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrOpen, err)
	}
	defer func() { _ = conn.Close() }()
	defer e.attachMu.RUnlock()
	if err := e.ensureInit(ctx, conn); err != nil {
		return err
	}
	var one int
	if err := conn.QueryRowContext(ctx, "SELECT 1").Scan(&one); err != nil {
		return fmt.Errorf("%w: %w", ErrExecute, err)
	}
	if one != 1 {
		return fmt.Errorf("%w: SELECT 1 returned %d", ErrExecute, one)
	}
	return nil
}

// CurrentDatabase returns the name of DuckDB's default database, which
// holds a table written without a catalog.
func (e *Executor) CurrentDatabase(ctx context.Context) (string, error) {
	conn, err := e.readConn(ctx)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrOpen, err)
	}
	defer func() { _ = conn.Close() }()
	defer e.attachMu.RUnlock()
	if err := e.ensureInit(ctx, conn); err != nil {
		return "", err
	}
	var name string
	if err := conn.QueryRowContext(ctx, "SELECT current_database()").Scan(&name); err != nil {
		return "", fmt.Errorf("%w: %w", ErrExecute, err)
	}
	return name, nil
}

// exclusivePoll is how often Exclusive tries the write lock.
const exclusivePoll = 10 * time.Millisecond

// Exclusive runs fn on a hardened connection while no query starts. It
// is for changes to the whole instance, such as a DETACH and ATTACH of a
// catalog. It does not wait for open results to close. The connection
// is taken before the lock, so a full pool does not block new queries
// while Exclusive waits. New queries also keep starting while Exclusive
// waits for running ones, so under steady load it may wait until ctx ends.
func (e *Executor) Exclusive(ctx context.Context, fn func(ctx context.Context, conn *sql.Conn) error) error {
	for {
		db := e.db.Load()
		conn, err := db.Conn(ctx)
		if err != nil {
			if e.db.Load() != db {
				continue
			}
			return fmt.Errorf("%w: %w", ErrConnUnavailable, err)
		}
		if done, err := e.exclusiveOn(ctx, db, conn, fn); done {
			return err
		}
	}
}

// exclusiveOn runs fn on conn under the write lock. It reports false when
// a Rebuild replaced db while it waited for the lock.
func (e *Executor) exclusiveOn(ctx context.Context, db *sql.DB, conn *sql.Conn, fn func(ctx context.Context, conn *sql.Conn) error) (bool, error) {
	defer func() { _ = conn.Close() }()
	if err := e.lockExclusive(ctx); err != nil {
		return true, err
	}
	defer e.attachMu.Unlock()
	if e.db.Load() != db {
		return false, nil
	}
	if err := e.ensureInit(ctx, conn); err != nil {
		return true, err
	}
	e.exclusiveRuns.Add(1)
	defer e.exclusiveRuns.Add(1)
	return true, fn(ctx, conn)
}

// lockExclusive takes the write side of attachMu. A blocked Lock makes
// every new RLock wait behind it, and QueryContext holds RLock until a
// blocking operator (aggregate, sort) is done. So one long query would
// stall all query starts. TryLock does not.
func (e *Executor) lockExclusive(ctx context.Context) error {
	for !e.attachMu.TryLock() {
		select {
		case <-ctx.Done():
			return wrapRunErr(ctx.Err())
		case <-time.After(exclusivePoll):
		}
	}
	return nil
}

// errRebuildRace is returned by Rebuild when an Exclusive call ran while
// the new instance was attached.
var errRebuildRace = errors.New("executor: the instance changed during the rebuild, try again")

// errRebuildBusy is returned by Rebuild when it could not take the write
// lock within rebuildSwapWait.
var errRebuildBusy = errors.New("executor: queries kept the instance busy, the rebuild will try again")

// rebuildSwapWait bounds the wait of Rebuild for the write lock. Under
// steady load TryLock may not win for long, and the new instance holds
// live connections to remote sources meanwhile. A var for tests.
var rebuildSwapWait = 5 * time.Second

// Rebuild opens a new DuckDB instance, runs the attach hook and the
// hardening on it, and then serves every new connection from it. A source
// that could not be attached at start can only be attached this way: the
// hardened instance refuses an ATTACH of postgres and mysql. The new
// instance is attached and hardened before any query can reach it, and
// queries keep running on the old one meanwhile. Only the swap holds the
// write lock. Results that are already open keep reading from the old
// instance. On an error the old instance stays in use.
func (e *Executor) Rebuild(ctx context.Context) error {
	runs := e.exclusiveRuns.Load()
	db, err := openDB(e.cfg)
	if err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return fmt.Errorf("%w: %w", ErrOpen, err)
	}
	// db is private to this call until the swap, so nothing else can use
	// it before ensureInit has hardened it.
	err = e.ensureInit(ctx, conn)
	_ = conn.Close()
	if err == nil {
		lockCtx, cancel := context.WithTimeout(ctx, rebuildSwapWait)
		err = e.lockExclusive(lockCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			err = errRebuildBusy
		}
	}
	if err != nil {
		_ = db.Close()
		return err
	}
	if e.exclusiveRuns.Load() != runs {
		e.attachMu.Unlock()
		_ = db.Close()
		return errRebuildRace
	}
	old := e.db.Swap(db)
	e.attachMu.Unlock()
	// Connections still in use keep the old instance alive until they
	// close.
	_ = old.Close()
	return nil
}

// Close drains the pool and releases the DuckDB instance. Safe to call
// multiple times.
func (e *Executor) Close() error {
	if e == nil {
		return nil
	}
	db := e.db.Load()
	if db == nil {
		return nil
	}
	return db.Close()
}

// ensureInit runs the attach + hardening sequence on conn if the
// instance hasn't already been initialised. The order matters:
// data-source drivers need to INSTALL/LOAD extensions (which requires
// external access) and ATTACH their catalogs before we lock the
// configuration down. We detect a fresh instance by probing
// lock_configuration. DuckDB starts with it false and, post-hardening,
// we set it true; once true, the setting can't be changed. Settings and
// ATTACH belong to the whole DuckDB instance, not to one connection, so
// "lock_configuration = true" means the instance is already hardened
// and every catalog is attached. In practice the first connection does
// the work and later connections skip it.
func (e *Executor) ensureInit(ctx context.Context, conn *sql.Conn) error {
	var locked bool
	row := conn.QueryRowContext(ctx, "SELECT value::BOOLEAN FROM duckdb_settings() WHERE name='lock_configuration'")
	if err := row.Scan(&locked); err != nil {
		return fmt.Errorf("%w: probe lock_configuration: %w", ErrExecute, err)
	}
	if locked {
		return nil
	}
	if e.cfg.AttachHook != nil {
		if err := e.cfg.AttachHook(ctx, conn); err != nil {
			return fmt.Errorf("%w: %w", ErrAttach, err)
		}
	}
	return applyHardening(ctx, conn, e.cfg.Harden)
}

// Scratch runs fn on a connection of a new in-memory DuckDB instance and
// closes the instance afterwards. It loads extensions from the same
// extension directory as the query instance. The instance is not
// hardened and holds nothing else, so it only serves to test whether a
// data source can be attached. No query of a client runs on it.
func (e *Executor) Scratch(ctx context.Context, fn func(ctx context.Context, conn *sql.Conn) error) error {
	db, err := openDB(Config{
		MaxOpen: 1,
		MaxIdle: 1,
		Harden:  HardenConfig{ExtensionDirectory: e.cfg.Harden.ExtensionDirectory},
	})
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrOpen, err)
	}
	defer func() { _ = conn.Close() }()
	return fn(ctx, conn)
}
