// Package store opens the database and keeps its schema current.
package store

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"path"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Advisory lock numbers. They only have to differ from each other.
const (
	migrateLock = 7_301_001
	rulesLock   = 7_301_002
)

// Open connects to the database. A schema, if given, is used instead of the
// default one; the demo keeps its data apart that way.
func Open(ctx context.Context, url, schema string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("DATABASE_URL: %w", err)
	}
	// A forgotten transaction must not hold locks for ever.
	cfg.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "60000"
	cfg.ConnConfig.RuntimeParams["application_name"] = "tenderwatch"
	if schema != "" {
		cfg.ConnConfig.RuntimeParams["search_path"] = schema
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to the database: %w", err)
	}
	return pool, nil
}

// Migrate applies the missing schema files in order, all in one transaction.
// Two instances starting together take turns on the lock.
func Migrate(ctx context.Context, db *pgxpool.Pool) error {
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrateLock); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_version (version int PRIMARY KEY)`); err != nil {
			return err
		}
		var have int
		if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM schema_version`).Scan(&have); err != nil {
			return err
		}
		for _, name := range names { // Glob returns them sorted
			num, _, _ := strings.Cut(path.Base(name), "_")
			v, err := strconv.Atoi(num)
			if err != nil {
				return fmt.Errorf("migration %s: %w", name, err)
			}
			if v <= have {
				continue
			}
			sql, err := migrations.ReadFile(name)
			if err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, string(sql)); err != nil {
				return fmt.Errorf("migration %s: %w", name, err)
			}
			if _, err := tx.Exec(ctx, `INSERT INTO schema_version VALUES ($1)`, v); err != nil {
				return err
			}
		}
		return nil
	})
}

// ShareRules lets a transaction match tenders against the rules. Many may hold
// it at once, but none together with OwnRules.
//
// Without it a tender could slip between the two sides: the downloader reads the
// rules before a new rule is committed, the new rule scans the tenders before
// this one is committed, and neither ever compares the pair.
func ShareRules(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, rulesLock)
	return err
}

// OwnRules lets a transaction change the rules, waiting for matching to pause.
func OwnRules(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, rulesLock)
	return err
}

// ForgetRules removes deleted rules for good once no tender refers to them.
func ForgetRules(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `DELETE FROM rules r WHERE deleted_at IS NOT NULL AND NOT EXISTS (SELECT FROM matches m WHERE m.rule_id = r.id)`)
	return err
}
