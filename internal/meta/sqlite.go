package meta

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

const busyTimeout = 5 * time.Second

// maxIdleConns is how many connections an OpenDB database keeps open between
// queries. A mount serves its ops concurrently, each op runs its queries one
// at a time, and a walk by 16 threads keeps up to 16 queries in flight per
// database. Past the idle limit database/sql closes each connection a query
// returns, so the next query opens a new one: it runs the DSN's pragmas and
// reads the schema again.
const maxIdleConns = 16

// connMaxIdleTime is how long a connection stays open with no query. Each
// connection keeps its own page cache, so a daemon whose mounts sit idle gives
// that memory back, and the next burst opens its connections once.
const connMaxIdleTime = 30 * time.Second

// testHookAfterWALSwitchBusy, when set, runs in OpenDB after a switch to WAL
// failed with SQLITE_BUSY, before the retry. The test catches a call that no
// longer runs or no longer precedes a retry.
var testHookAfterWALSwitchBusy func()

// dsn names path with busy_timeout and pragmas set on every connection.
func dsn(path string, pragmas ...string) string {
	params := url.Values{}
	params.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", busyTimeout.Milliseconds()))
	for _, pragma := range pragmas {
		params.Add("_pragma", pragma)
	}
	// A transaction takes the write lock at BEGIN, so another connection's
	// write waits out busy_timeout. SQLite fails a read transaction's upgrade
	// to a write at once with SQLITE_BUSY, without the busy handler. A
	// transaction begun with sql.TxOptions{ReadOnly: true} stays deferred.
	params.Add("_txlock", "immediate")
	return (&url.URL{Scheme: "file", Path: path, RawQuery: params.Encode()}).String()
}

func OpenDB(path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("mkdir db dir: %w", err)
	}
	// In WAL mode NORMAL syncs the WAL only at checkpoints. A process crash
	// loses no commit; an OS crash can lose the commits since the last sync.
	db, err := sql.Open("sqlite", dsn(path, "foreign_keys(ON)", "synchronous(NORMAL)"))
	if err != nil {
		return nil, err
	}
	db.SetMaxIdleConns(maxIdleConns)
	db.SetConnMaxIdleTime(connMaxIdleTime)
	// Switching a new database to WAL upgrades a read lock to a write lock.
	// SQLite fails an upgrade with SQLITE_BUSY at once, without the busy
	// handler, so concurrent first opens retry it until busy_timeout.
	for deadline := time.Now().Add(busyTimeout); ; time.Sleep(10 * time.Millisecond) {
		_, err = db.Exec(`PRAGMA journal_mode=WAL;`)
		if err == nil {
			return db, nil
		}
		if !IsBusy(err) || time.Now().After(deadline) {
			db.Close()
			return nil, err
		}
		if testHookAfterWALSwitchBusy != nil {
			testHookAfterWALSwitchBusy()
		}
	}
}

// IsBusy reports whether err is SQLITE_BUSY: another connection held a lock
// past busy_timeout, or a lock upgrade failed at once.
func IsBusy(err error) bool {
	var sqliteErr *sqlite.Error
	return errors.As(err, &sqliteErr) && sqliteErr.Code()&0xff == sqlite3.SQLITE_BUSY
}

// OpenForReading opens a database for a caller that only reads, such as the
// fsmonitor hook, which Git runs on every command that reads the index. Of
// OpenDB's pragmas it sets only busy_timeout. It creates no directory,
// switches no database to WAL and sets none of the pragmas that only writes
// need. A database that OpenDB created stays in WAL mode, which SQLite
// records in the file. Like any SQLite open, its first connection creates an
// empty database file when none exists.
func OpenForReading(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", dsn(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return db, nil
}

// A Migration changes the schema inside the transaction Migrate holds on
// conn. It must not begin, commit or roll back a transaction.
type Migration func(ctx context.Context, conn *sql.Conn) error

// SQL returns a Migration that runs stmts in order.
func SQL(stmts ...string) Migration {
	return func(ctx context.Context, conn *sql.Conn) error {
		for _, stmt := range stmts {
			if _, err := conn.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		return nil
	}
}

// Migrate applies the migrations db lacks. PRAGMA user_version counts the
// migrations applied, so migrations[i] runs only while it is i. Append a
// migration to change a schema; never edit one that has shipped.
//
// Each migration runs in its own transaction, which takes the write lock
// before it reads: a deferred transaction that reads and then writes fails at
// once with SQLITE_BUSY while another connection writes, where BEGIN
// IMMEDIATE waits out busy_timeout. The transaction reads user_version again,
// so concurrent first opens apply each migration once. A current database
// costs one read and takes no lock.
//
// On an error the caller must close db: a connection whose ROLLBACK failed
// stays inside the transaction. The error names no database, so the caller
// wraps it with the path.
func Migrate(ctx context.Context, db *sql.DB, migrations []Migration) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	version, err := userVersion(ctx, conn, len(migrations))
	for err == nil && version < len(migrations) {
		version, err = migrateNext(ctx, conn, migrations)
	}
	return err
}

// Migrated reports whether db has every migration, so Migrate would change
// nothing. It fails as Migrate does on a database a newer build wrote.
func Migrated(ctx context.Context, db *sql.DB, migrations []Migration) (bool, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	version, err := userVersion(ctx, conn, len(migrations))
	return version == len(migrations), err
}

// testHookBeforeBegin, when set, runs in a migration step before it takes the
// write lock. Keep the call between Migrate's first read of user_version and
// BEGIN IMMEDIATE. The test misses a call moved before that read: it then
// passes without the interleaving it names. A call moved past BEGIN IMMEDIATE
// fails the test with SQLITE_BUSY after busy_timeout.
var testHookBeforeBegin func()

// migrateNext applies the next migration, if any, and returns the version
// the database reached.
func migrateNext(ctx context.Context, conn *sql.Conn, migrations []Migration) (version int, err error) {
	if testHookBeforeBegin != nil {
		testHookBeforeBegin()
	}
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`)
		}
	}()
	version, err = userVersion(ctx, conn, len(migrations))
	if err != nil || version == len(migrations) {
		return version, err
	}
	if err := migrations[version](ctx, conn); err != nil {
		return 0, fmt.Errorf("migration %d: %w", version+1, err)
	}
	version++
	// PRAGMA takes no bound parameters.
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, version)); err != nil {
		return 0, err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return 0, err
	}
	committed = true
	return version, nil
}

func userVersion(ctx context.Context, conn *sql.Conn, latest int) (int, error) {
	var version int
	if err := conn.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return 0, err
	}
	if version > latest {
		return 0, fmt.Errorf("schema version %d is newer than this build's %d: a newer artifact-fs wrote the database; upgrade artifact-fs to open it", version, latest)
	}
	return version, nil
}

// Columns returns the names of table's columns, for a migration that probes
// a schema older builds left behind.
func Columns(ctx context.Context, conn *sql.Conn, table string) (map[string]bool, error) {
	rows, err := conn.QueryContext(ctx, `SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}
