package db

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
)

const pragmaDSN = "_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(30000)&_pragma=foreign_keys(1)"

// Open opens a SQLite database using modernc.org/sqlite and applies the
// runtime PRAGMAs (WAL, NORMAL synchronous, 30s busy timeout, foreign keys).
// It accepts the same DATABASE_URL forms as config.ParseSQLitePath, or a plain
// filesystem path / ":memory:".
func Open(databaseURL string) (*sql.DB, error) {
	path := databaseURL
	trimmed := strings.TrimSpace(path)
	for _, prefix := range []string{"sqlite+aiosqlite:///", "sqlite:///"} {
		if strings.HasPrefix(trimmed, prefix) {
			trimmed = strings.TrimPrefix(trimmed, prefix)
			break
		}
	}
	if strings.HasPrefix(trimmed, "sqlite://") {
		trimmed = strings.TrimPrefix(trimmed, "sqlite://")
	}
	if trimmed == "" {
		trimmed = ":memory:"
	}

	var dsn string
	isMemory := trimmed == ":memory:" || strings.HasPrefix(trimmed, "file::memory:")
	if isMemory {
		if strings.HasPrefix(trimmed, "file:") {
			sep := "?"
			if strings.Contains(trimmed, "?") {
				sep = "&"
			}
			dsn = trimmed + sep + pragmaDSN
		} else {
			dsn = "file::memory:?" + pragmaDSN
		}
	} else if strings.HasPrefix(trimmed, "file:") {
		sep := "?"
		if strings.Contains(trimmed, "?") {
			sep = "&"
		}
		dsn = trimmed + sep + pragmaDSN
	} else {
		sep := "?"
		if strings.Contains(trimmed, "?") {
			sep = "&"
		}
		dsn = "file:" + trimmed + sep + pragmaDSN
	}

	database, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if isMemory {
		// A private in-memory database must stay on one connection.
		database.SetMaxOpenConns(1)
		database.SetMaxIdleConns(1)
	}
	if err := database.Ping(); err != nil {
		database.Close()
		return nil, err
	}
	// Re-assert pragmas on the initial connection as a belt-and-braces check
	// for drivers that ignore DSN parameters.
	if _, err := database.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		database.Close()
		return nil, err
	}
	if _, err := database.Exec(`PRAGMA synchronous=NORMAL`); err != nil {
		database.Close()
		return nil, err
	}
	if _, err := database.Exec(`PRAGMA busy_timeout=30000`); err != nil {
		database.Close()
		return nil, err
	}
	if _, err := database.Exec(`PRAGMA foreign_keys=ON`); err != nil {
		database.Close()
		return nil, err
	}
	return database, nil
}

// WithTx runs fn inside a transaction, rolling back on error or panic.
func WithTx(ctx context.Context, db *sql.DB, fn func(tx *sql.Tx) error) (err error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		if recovered := recover(); recovered != nil {
			_ = tx.Rollback()
			panic(recovered)
		}
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	if err = fn(tx); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}
