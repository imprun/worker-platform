package jobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

func verifyJobPrivileges(ctx context.Context, tx pgx.Tx, siteSessions bool) error {
	var shared, elevated, complete bool
	err := tx.QueryRow(ctx, `
		WITH expected_job_tables(name) AS (
			SELECT pg_catalog.unnest(ARRAY['wp_job_migrations', 'wp_job_revisions', 'wp_job_runs', 'wp_job_attempts',
				'wp_job_results', 'wp_job_site_sessions', 'wp_job_reauth_requests', 'wp_job_pool_limits',
				'wp_job_publications'])
		), job_tables AS (
			SELECT r.oid, r.relname, r.relowner, r.relnamespace
			FROM expected_job_tables expected
			JOIN pg_catalog.pg_class r ON r.oid = pg_catalog.to_regclass(expected.name) AND r.relkind IN ('r', 'p')
		), usable_roles AS (
			SELECT r.* FROM pg_catalog.pg_roles r
			WHERE r.rolname = current_user OR CASE
				WHEN pg_catalog.current_setting('server_version_num')::int >= 160000
				THEN pg_catalog.pg_has_role(session_user, r.oid, 'SET')
				ELSE pg_catalog.pg_has_role(session_user, r.oid, 'MEMBER')
			END
		)
		SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_class r
			WHERE r.relname IN ('worker_apps', 'worker_app_production_releases', 'worker_pool_assignments')
				AND r.relkind IN ('r', 'p', 'v', 'm', 'f')
		), EXISTS (
			SELECT 1 FROM usable_roles role
			JOIN pg_catalog.pg_database db ON db.datname = current_database()
			WHERE role.rolsuper OR role.rolcreaterole OR role.rolcreatedb OR role.rolreplication OR role.rolbypassrls
			    OR pg_catalog.pg_has_role(role.oid, db.datdba, 'USAGE')
			    OR pg_catalog.has_database_privilege(role.oid, db.oid, 'CREATE')
			    OR EXISTS (
				SELECT 1 FROM job_tables r
				WHERE pg_catalog.pg_has_role(role.oid, r.relowner, 'USAGE')
				    OR pg_catalog.has_schema_privilege(role.oid, r.relnamespace, 'CREATE')
				    OR pg_catalog.has_table_privilege(role.oid, r.oid, 'TRUNCATE, TRIGGER')
				    OR CASE WHEN pg_catalog.current_setting('server_version_num')::int >= 170000
					THEN pg_catalog.has_table_privilege(role.oid, r.oid, 'MAINTAIN')
					ELSE false END
				    OR r.relname = 'wp_job_migrations' AND (
					pg_catalog.has_any_column_privilege(role.oid, r.oid, 'INSERT, UPDATE')
					OR pg_catalog.has_table_privilege(role.oid, r.oid, 'DELETE')
				    )
			    )
		), (SELECT count(*) FROM job_tables) = (SELECT count(*) FROM expected_job_tables)`).Scan(&shared, &elevated, &complete)
	if err != nil {
		return fmt.Errorf("verify PostgreSQL Job runtime isolation: %w", err)
	}
	if shared {
		return errors.New("PostgreSQL Job runtime must use a database separate from Worker Apps and Production releases")
	}
	if elevated {
		return errors.New("PostgreSQL Job runtime role has elevated schema or table privileges")
	}
	if !complete {
		return errors.New("PostgreSQL Job runtime tables are incomplete")
	}

	var canWrite bool
	// Locking a published revision with FOR SHARE also requires UPDATE on at least one column.
	err = tx.QueryRow(ctx, `
		WITH required(relation, privilege, columns, site_sessions) AS (VALUES
			('wp_job_runs', 'INSERT',
				ARRAY['namespace', 'worker', 'worker_uid', 'revision', 'idempotency_key', 'input', 'deadline_at', 'site_session_id'], false),
			('wp_job_runs', 'UPDATE', ARRAY['state', 'reason', 'due_at', 'lease_id', 'lease_until'], true),
			('wp_job_site_sessions', 'INSERT', ARRAY['id', 'namespace', 'worker_uid', 'ref', 'version', 'encrypted_state', 'expires_at'], true),
			('wp_job_site_sessions', 'UPDATE', ARRAY['version', 'encrypted_state', 'expires_at'], true),
			('wp_job_reauth_requests', 'UPDATE', ARRAY['state', 'expected_version', 'completed_version'], true)
		)
		SELECT pg_catalog.has_any_column_privilege('wp_job_publications', 'UPDATE') AND NOT EXISTS (
			SELECT 1 FROM required
			CROSS JOIN LATERAL pg_catalog.unnest(required.columns) AS expected(name)
			WHERE (NOT required.site_sessions OR $1::boolean)
			    AND NOT COALESCE(pg_catalog.has_column_privilege(
				pg_catalog.to_regclass(required.relation), expected.name, required.privilege), false)
		)`, siteSessions).Scan(&canWrite)
	if err != nil {
		return fmt.Errorf("verify PostgreSQL Job runtime write privileges: %w", err)
	}
	if !canWrite {
		return errors.New("PostgreSQL Job runtime lacks required API write privileges")
	}
	return nil
}
