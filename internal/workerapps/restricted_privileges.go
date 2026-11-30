package workerapps

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// RequirePoolAssignmentWrites verifies that a restricted service with a pool
// catalog can insert assignments. A service without a catalog can omit this grant.
func (s *Service) RequirePoolAssignmentWrites(ctx context.Context) error {
	if !s.restricted {
		return nil
	}
	return checkRestrictedAppPrivileges(ctx, s.db, true, s.actorRetirement)
}

func checkRestrictedAppPrivileges(ctx context.Context, db *pgxpool.Pool, requirePoolWrites, actorRetirement bool) error {
	var bounded, sufficient bool
	// PostgreSQL resolves PUBLIC and inherited grants for each principal. Check
	// the login role too so a startup role setting cannot hide broader rights.
	err := db.QueryRow(ctx, `
		WITH server AS (
			SELECT pg_catalog.current_setting('server_version_num')::int AS version
		), runtime_roles AS MATERIALIZED (
			SELECT role.* FROM pg_catalog.pg_roles role CROSS JOIN server
			WHERE role.rolname IN (current_user, session_user) OR CASE
				WHEN server.version >= 160000 THEN pg_catalog.pg_has_role(session_user, role.oid, 'SET')
				ELSE pg_catalog.pg_has_role(session_user, role.oid, 'MEMBER')
			END
		), resources AS (
			SELECT resource.oid, resource.relname, resource.relowner, resource.relnamespace, ns.nspowner
			FROM pg_catalog.pg_class app
			JOIN pg_catalog.pg_namespace ns ON ns.oid = app.relnamespace
			JOIN pg_catalog.pg_class resource ON resource.relnamespace = ns.oid
			WHERE app.oid = pg_catalog.to_regclass('worker_apps') AND resource.relkind = 'r'
				AND (resource.oid = app.oid OR resource.relname = 'worker_app_production_releases'
					OR (resource.relname = 'worker_pool_assignments'
						AND resource.oid = pg_catalog.to_regclass('worker_pool_assignments')))
		), allowed_writes(relation, operation, columns, required) AS (
			VALUES
				('worker_apps', 'INSERT', ARRAY['organization_id', 'project_id', 'app_id', 'name', 'profile', 'package'], true),
				('worker_apps', 'UPDATE', CASE WHEN $2::boolean THEN ARRAY['deletion_request', 'deleted_at', 'retirement_actor']
					ELSE ARRAY['deletion_request', 'deleted_at'] END, true),
				('worker_pool_assignments', 'INSERT', ARRAY['organization_id', 'project_id', 'worker_pool_id', 'assignment_id',
					'profile', 'profile_uid', 'profile_generation'], $1::boolean),
				('worker_pool_assignments', 'UPDATE', ARRAY[]::text[], false)
		)
		SELECT
			(SELECT count(*) FROM resources) = 3
			AND NOT EXISTS (
				SELECT 1 FROM runtime_roles role
				JOIN pg_catalog.pg_database db ON db.datname = current_database()
				WHERE role.rolsuper OR role.rolcreaterole OR role.rolcreatedb OR role.rolreplication OR role.rolbypassrls
					OR pg_catalog.pg_has_role(role.oid, db.datdba, 'USAGE')
					OR pg_catalog.has_database_privilege(role.oid, db.oid, 'CREATE')
			)
			AND NOT EXISTS (
				SELECT 1 FROM resources r CROSS JOIN runtime_roles role CROSS JOIN server
				WHERE pg_catalog.pg_has_role(role.oid, r.relowner, 'USAGE')
					OR pg_catalog.pg_has_role(role.oid, r.nspowner, 'USAGE')
					OR pg_catalog.has_schema_privilege(role.oid, r.relnamespace, 'CREATE')
					OR pg_catalog.has_table_privilege(role.oid, r.oid, 'INSERT, UPDATE, DELETE, TRUNCATE, TRIGGER')
					OR CASE WHEN server.version >= 170000 THEN pg_catalog.has_table_privilege(role.oid, r.oid, 'MAINTAIN') ELSE false END
					OR pg_catalog.has_any_column_privilege(role.oid, r.oid, 'REFERENCES')
					OR (r.relname = 'worker_app_production_releases'
						AND pg_catalog.has_any_column_privilege(role.oid, r.oid, 'SELECT, INSERT, UPDATE'))
			)
			AND NOT EXISTS (
				SELECT 1 FROM resources r
				JOIN pg_catalog.pg_proc guard ON guard.pronamespace = r.relnamespace
					AND guard.proname = 'worker_apps_guard_retirement' AND guard.pronargs = 0
				CROSS JOIN runtime_roles role
				WHERE r.relname = 'worker_apps' AND pg_catalog.pg_has_role(role.oid, guard.proowner, 'USAGE')
			)
			AND NOT EXISTS (
				SELECT 1 FROM resources r
				JOIN allowed_writes w ON w.relation = r.relname
				JOIN pg_catalog.pg_attribute a ON a.attrelid = r.oid AND a.attnum > 0 AND NOT a.attisdropped
				CROSS JOIN runtime_roles role
				WHERE a.attname::text <> ALL(w.columns) AND pg_catalog.has_column_privilege(role.oid, r.oid, a.attnum, w.operation)
			),
			NOT EXISTS (
				SELECT 1 FROM resources r
				JOIN allowed_writes w ON w.relation = r.relname
				CROSS JOIN LATERAL pg_catalog.unnest(w.columns) AS allowed(column_name)
				WHERE w.required
					AND NOT pg_catalog.has_column_privilege(current_user, r.oid, allowed.column_name, w.operation)
			)`, requirePoolWrites, actorRetirement).Scan(&bounded, &sufficient)
	if err != nil {
		return fmt.Errorf("verify Worker Apps PostgreSQL privileges: %w", err)
	}
	if !bounded {
		return errors.New("Worker Apps runtime role has protected or excessive PostgreSQL privileges")
	}
	if !sufficient {
		return errors.New("Worker Apps runtime role is missing required PostgreSQL column writes")
	}
	return nil
}
