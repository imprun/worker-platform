package workerapps

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
)

func TestRestrictedAppRetirementPostgres(t *testing.T) {
	ownerDSN, runtimeDSN := restrictedFixtureDSNs(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("worker_restricted_test_%x", suffix)
	qualifiedSchema := pgx.Identifier{schema}.Sanitize()
	owner := restrictedFixturePool(t, ownerDSN, schema)
	runtimePool := restrictedFixturePool(t, runtimeDSN, schema)
	exec := func(db *pgxpool.Pool, sql string) {
		t.Helper()
		if _, err := db.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(owner, "CREATE SCHEMA "+qualifiedSchema)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := owner.Exec(cleanup, "DROP SCHEMA "+qualifiedSchema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	var runtimeUser string
	if err := runtimePool.QueryRow(ctx, "SELECT current_user").Scan(&runtimeUser); err != nil {
		t.Fatal(err)
	}
	role := pgx.Identifier{runtimeUser}.Sanitize()
	if err := initializeAppSchema(ctx, owner); err != nil {
		t.Fatal(err)
	}
	exec(owner, "GRANT USAGE ON SCHEMA "+qualifiedSchema+" TO "+role)
	exec(owner, "GRANT SELECT ON worker_apps, worker_pool_assignments TO "+role)
	exec(owner, "GRANT INSERT (organization_id, project_id, app_id, name, profile, package), "+
		"UPDATE (deletion_request, deleted_at) ON worker_apps TO "+role)
	kube := fake.NewSimpleDynamicClient(runtime.NewScheme())
	target := func(context.Context, ProjectScope, string) (DevelopmentTarget, error) {
		t.Error("retained app should be refused before selecting a Kubernetes target")
		return DevelopmentTarget{}, nil
	}
	if _, err := NewRestrictedService(ctx, runtimePool, kube, target, false); err == nil {
		t.Fatal("runtime started before owner installed the retirement guard")
	}
	for range 2 {
		if err := ProvisionRestricted(ctx, owner); err != nil {
			t.Fatal(err)
		}
	}
	// The existing Production startup reruns the same bootstrap against the shared schema.
	if err := initializeAppSchema(ctx, owner); err != nil {
		t.Fatal(err)
	}
	service, err := NewRestrictedService(ctx, runtimePool, kube, target, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRestrictedService(ctx, owner, kube, target, false); err == nil {
		t.Fatal("restricted runtime accepted an owner DSN")
	}

	exec(runtimePool, `INSERT INTO worker_apps (organization_id, project_id, app_id, name, profile, package)
		VALUES ('org', 'project', 'app', 'name', 'profile', '{}')`)
	tx, err := owner.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(ctx, "SELECT app_id FROM worker_apps WHERE app_id = 'app' FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO worker_app_production_releases
		(release_id, organization_id, project_id, app_id, promotion_id, snapshot)
		VALUES ('release', 'org', 'project', 'app', 'promotion', '{}')`); err != nil {
		t.Fatal(err)
	}
	caller, err := runtimePool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pid := caller.Conn().PgConn().PID()
	devContext, cancelDev := context.WithCancel(ctx)
	attempt := make(chan error, 1)
	finished := make(chan struct{})
	defer func() {
		cancelDev()
		<-finished
		caller.Release()
	}()
	go func() {
		defer close(finished)
		_, err := caller.Exec(devContext, "UPDATE worker_apps SET deleted_at = CURRENT_TIMESTAMP WHERE app_id = 'app'")
		attempt <- err
	}()
	concurrent := false
	for !concurrent {
		select {
		case err := <-attempt:
			t.Fatalf("raw tombstone finished before the release transaction committed: %v", err)
		default:
		}
		if err := owner.QueryRow(ctx, "SELECT cardinality(pg_blocking_pids($1)) > 0", int32(pid)).Scan(&concurrent); err != nil {
			t.Fatal(err)
		}
		if !concurrent {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-attempt; retirementWriteError(err) != ErrProductionReleaseRetained {
		t.Fatalf("concurrent direct tombstone observed an outdated release snapshot: %v", err)
	}
	removed, err := service.Delete(ctx, ProjectScope{OrganizationID: "org", ProjectID: "project"}, "app", func(string) error {
		t.Error("retained app should be refused before authorizing retirement")
		return nil
	})
	if removed || err != ErrProductionReleaseRetained {
		t.Fatalf("restricted delete returned removed=%t, err=%v", removed, err)
	}

	exec(owner, "GRANT SELECT (app_id) ON worker_app_production_releases TO "+role)
	if _, err := NewRestrictedService(ctx, runtimePool, kube, target, false); err == nil {
		t.Fatal("restricted runtime accepted direct column access to production releases")
	}
}

func restrictedFixtureDSNs(t *testing.T) (string, string) {
	t.Helper()
	ownerDSN, runtimeDSN := os.Getenv("WORKER_APP_TEST_DSN"), os.Getenv("WORKER_APP_RESTRICTED_TEST_DSN")
	if ownerDSN == "" || runtimeDSN == "" {
		if os.Getenv("WORKER_RESTRICTED_TEST_REQUIRED") == "1" {
			t.Fatal("required PostgreSQL tests need WORKER_APP_TEST_DSN and WORKER_APP_RESTRICTED_TEST_DSN")
		}
		t.Skip("set owner and restricted runtime DSNs for the same isolated PostgreSQL fixture")
	}
	return ownerDSN, runtimeDSN
}

func restrictedFixturePool(t *testing.T, dsn, schema string) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid isolated PostgreSQL fixture DSN")
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
