package workerapps

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/client-go/dynamic"
)

//go:embed restricted_schema.sql
var restrictedSchemaSQL string

// ProvisionRestricted installs the app schema and the retirement guard as the schema owner.
func ProvisionRestricted(ctx context.Context, db *pgxpool.Pool) error {
	return migrateAppSchema(ctx, db, schemaSQL+"\n"+restrictedSchemaSQL)
}

// NewRestrictedService opens the prepared schema without performing migrations.
func NewRestrictedService(ctx context.Context, db *pgxpool.Pool, kube dynamic.Interface, target TargetResolver, actorRetirement bool) (*Service, error) {
	service, err := newService(db, kube, target)
	if err != nil {
		return nil, err
	}
	if err := checkRestrictedAppSchema(ctx, db, actorRetirement); err != nil {
		return nil, err
	}
	service.restricted = true
	service.actorRetirement = actorRetirement
	return service, nil
}

func checkRestrictedAppSchema(ctx context.Context, db *pgxpool.Pool, actorRetirement bool) error {
	if _, err := db.Exec(ctx, "SELECT "+appColumns+", organization_id, deleted_at, retirement_actor FROM worker_apps WHERE FALSE"); err != nil {
		return fmt.Errorf("verify prepared Worker Apps table: %w", err)
	}
	if _, err := db.Exec(ctx, `SELECT organization_id, project_id, worker_pool_id, assignment_id, profile, profile_uid, profile_generation
		FROM worker_pool_assignments WHERE FALSE`); err != nil {
		return fmt.Errorf("verify prepared Worker Pool assignments table: %w", err)
	}

	// The embedded provisioning SQL is the source of truth for the guard version.
	expectedBody := strings.SplitN(restrictedSchemaSQL, "$guard$", 3)
	if len(expectedBody) != 3 || strings.TrimSpace(expectedBody[1]) == "" {
		return errors.New("embedded Worker Apps retirement guard body is missing")
	}
	var protected bool
	// pg_trigger.tgtype 19 identifies a row-level BEFORE UPDATE trigger.
	err := db.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_catalog.pg_trigger guard
		JOIN pg_catalog.pg_class apps ON apps.oid = guard.tgrelid
		JOIN pg_catalog.pg_attribute actor ON actor.attrelid = apps.oid AND actor.attname = 'retirement_actor'
			AND actor.atttypid = 'pg_catalog.jsonb'::pg_catalog.regtype AND NOT actor.attnotnull
			AND NOT actor.attisdropped AND actor.attgenerated = ''
		JOIN pg_catalog.pg_class releases ON releases.relnamespace = apps.relnamespace
			AND releases.relname = 'worker_app_production_releases'
		JOIN pg_catalog.pg_proc body ON body.oid = guard.tgfoid
		JOIN pg_catalog.pg_language lang ON lang.oid = body.prolang AND lang.lanname = 'plpgsql'
		JOIN pg_catalog.pg_constraint app_ref ON app_ref.conrelid = releases.oid AND app_ref.confrelid = apps.oid
			AND app_ref.contype = 'f' AND app_ref.convalidated AND NOT app_ref.condeferrable
			AND app_ref.confdeltype = 'a' AND app_ref.confupdtype = 'a'
			AND (
				SELECT pg_catalog.array_agg(col.attname::text ORDER BY key.position)
				FROM pg_catalog.unnest(app_ref.conkey) WITH ORDINALITY AS key(number, position)
				JOIN pg_catalog.pg_attribute col ON col.attrelid = releases.oid AND col.attnum = key.number
				WHERE NOT col.attisdropped
			) = ARRAY['organization_id', 'project_id', 'app_id']
			AND (
				SELECT pg_catalog.array_agg(col.attname::text ORDER BY key.position)
				FROM pg_catalog.unnest(app_ref.confkey) WITH ORDINALITY AS key(number, position)
				JOIN pg_catalog.pg_attribute col ON col.attrelid = apps.oid AND col.attnum = key.number
				WHERE NOT col.attisdropped
			) = ARRAY['organization_id', 'project_id', 'app_id']
		WHERE apps.oid = pg_catalog.to_regclass('worker_apps')
			AND guard.tgname = 'worker_apps_retirement_guard'
			AND guard.tgtype = 19 AND guard.tgenabled = 'A'
			AND NOT guard.tgisinternal AND guard.tgqual IS NULL
			AND guard.tgnargs = 0 AND guard.tgattr = ''::pg_catalog.int2vector
			AND body.proname = 'worker_apps_guard_retirement' AND body.pronamespace = apps.relnamespace
			AND body.prosecdef AND body.provolatile = 'v'
			AND body.proconfig = ARRAY['search_path=pg_catalog, pg_temp']
			AND pg_catalog.replace(body.prosrc, E'\r\n', E'\n') COLLATE pg_catalog."C" = $1
	)`, strings.ReplaceAll(expectedBody[1], "\r\n", "\n")).Scan(&protected)
	if err != nil {
		return fmt.Errorf("verify prepared Worker Apps retirement guard: %w", err)
	}
	if !protected {
		return errors.New("Worker Apps retirement column, guard, or production release foreign key does not match the prepared schema")
	}
	return checkRestrictedAppPrivileges(ctx, db, false, actorRetirement)
}
