package jobs

import (
	"context"
	_ "embed"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed schema.sql
var schemaSQL string

//go:embed schema_site_sessions.sql
var siteSessionSchema string

//go:embed schema_pool_slots.sql
var poolSlotSchema string

//go:embed schema_publications.sql
var publicationSchema string

var schemaMigrations = []struct {
	version int32
	sql     string
}{
	{2, siteSessionSchema},
	{3, poolSlotSchema},
	{4, publicationSchema},
}

// MigrateFile runs Job schema provisioning with the owner DSN.
func MigrateFile(ctx context.Context, dsnFile string) error {
	dsn, err := readDSNFile(dsnFile)
	if err != nil {
		return err
	}
	pool, err := openPool(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()
	return initializeSchema(ctx, pool)
}

func initializeSchema(ctx context.Context, pool *pgxpool.Pool) error {
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(1230002533, 1)"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, schemaSQL); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "CREATE TABLE IF NOT EXISTS wp_job_migrations (version integer PRIMARY KEY)"); err != nil {
			return err
		}
		for _, migration := range schemaMigrations {
			added, err := tx.Exec(ctx, "INSERT INTO wp_job_migrations VALUES ($1) ON CONFLICT DO NOTHING", migration.version)
			if err != nil {
				return err
			}
			if added.RowsAffected() == 1 {
				if _, err := tx.Exec(ctx, migration.sql); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return errors.New("initialize PostgreSQL Job schema")
	}
	return nil
}

func verifyPreparedSchema(ctx context.Context, pool *pgxpool.Pool, siteSessions bool) error {
	return pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := verifyJobSchema(ctx, tx); err != nil {
			return err
		}
		return verifyJobPrivileges(ctx, tx, siteSessions)
	})
}

func verifyJobSchema(ctx context.Context, tx pgx.Tx) error {
	versions := make([]int32, 0, len(schemaMigrations))
	for _, migration := range schemaMigrations {
		versions = append(versions, migration.version)
	}
	var applied int
	err := tx.QueryRow(ctx, "SELECT count(*) FROM wp_job_migrations WHERE version = ANY($1)", versions).Scan(&applied)
	if err != nil {
		return fmt.Errorf("read PostgreSQL Job migration history: %w", err)
	}
	if applied != len(versions) {
		return errors.New("PostgreSQL Job schema migrations are incomplete")
	}
	// Resolve expected relations and migration-added columns without reading Job rows.
	_, err = tx.Exec(ctx, `SELECT r.site_session_id, a.site_session_version, a.reauth_required, v.worker_pool
		FROM wp_job_runs r, wp_job_attempts a, wp_job_revisions v, wp_job_results,
			wp_job_site_sessions, wp_job_reauth_requests, wp_job_pool_limits, wp_job_publications
		LIMIT 0`)
	if err != nil {
		return fmt.Errorf("verify PostgreSQL Job schema: %w", err)
	}
	return nil
}
