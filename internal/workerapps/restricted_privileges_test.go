package workerapps

import (
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
)

func TestRestrictedAppEffectivePrivilegesPostgres(t *testing.T) {
	ownerDSN, runtimeDSN := restrictedFixtureDSNs(t)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()

	suffix := strings.ToLower(rand.Text()[:12])
	schema := "worker_acl_" + suffix
	quotedSchema := pgx.Identifier{schema}.Sanitize()
	owner := restrictedFixturePool(t, ownerDSN, schema)
	dev := restrictedFixturePool(t, runtimeDSN, schema)
	exec := func(t *testing.T, statement string) {
		t.Helper()
		if _, err := owner.Exec(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}

	exec(t, "CREATE SCHEMA "+quotedSchema)
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := owner.Exec(cleanup, "DROP SCHEMA "+quotedSchema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	if err := ProvisionRestricted(ctx, owner); err != nil {
		t.Fatal(err)
	}
	var runtimeUser string
	if err := dev.QueryRow(ctx, "SELECT session_user").Scan(&runtimeUser); err != nil {
		t.Fatal(err)
	}
	role := pgx.Identifier{runtimeUser}.Sanitize()
	exec(t, "GRANT USAGE ON SCHEMA "+quotedSchema+" TO "+role)
	exec(t, "GRANT SELECT ON worker_apps, worker_pool_assignments TO "+role)
	grantRuntimeWrites := func(t *testing.T) {
		exec(t, "GRANT INSERT (organization_id, project_id, app_id, name, profile, package), "+
			"UPDATE (deletion_request, deleted_at) ON worker_apps TO "+role)
		exec(t, "GRANT INSERT (organization_id, project_id, worker_pool_id, assignment_id, "+
			"profile, profile_uid, profile_generation) ON worker_pool_assignments TO "+role)
	}
	grantRuntimeWrites(t)

	kube := fake.NewSimpleDynamicClient(runtime.NewScheme())
	target := func(context.Context, ProjectScope, string) (DevelopmentTarget, error) {
		return DevelopmentTarget{}, nil
	}
	start := func(t *testing.T, want string) *Service {
		t.Helper()
		service, err := NewRestrictedService(ctx, dev, kube, target, false)
		switch {
		case want == "" && err != nil:
			t.Fatalf("exact PostgreSQL privileges refused: %v", err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Fatalf("want failure containing %q, got %v", want, err)
		}
		return service
	}
	service := start(t, "")
	if err := service.RequirePoolAssignmentWrites(ctx); err != nil {
		t.Fatal(err)
	}

	const excess = "protected or excessive"
	const missing = "missing required"
	for _, test := range []struct {
		name, grant string
	}{
		{"app table insert", "INSERT ON worker_apps"},
		{"app table update", "UPDATE ON worker_apps"},
		{"app insert retirement column", "INSERT (deleted_at) ON worker_apps"},
		{"app update package column", "UPDATE (package) ON worker_apps"},
		{"pool table insert", "INSERT ON worker_pool_assignments"},
		{"pool table update", "UPDATE ON worker_pool_assignments"},
		{"pool column update", "UPDATE (profile) ON worker_pool_assignments"},
		{"pool table delete", "DELETE ON worker_pool_assignments"},
		{"pool table truncate", "TRUNCATE ON worker_pool_assignments"},
		{"pool column references", "REFERENCES (project_id) ON worker_pool_assignments"},
	} {
		t.Run(test.name, func(t *testing.T) {
			exec(t, "GRANT "+test.grant+" TO "+role)
			defer func() {
				exec(t, "REVOKE "+test.grant+" FROM "+role)
				// PostgreSQL also revokes matching column grants when revoking a table grant.
				grantRuntimeWrites(t)
			}()
			start(t, excess)
		})
	}
	t.Run("public grant", func(t *testing.T) {
		exec(t, "GRANT UPDATE (name) ON worker_apps TO PUBLIC")
		start(t, excess)
		exec(t, "REVOKE UPDATE (name) ON worker_apps FROM PUBLIC")
	})
	t.Run("database create", func(t *testing.T) {
		var database string
		if err := owner.QueryRow(ctx, "SELECT current_database()").Scan(&database); err != nil {
			t.Fatal(err)
		}
		grant := "CREATE ON DATABASE " + pgx.Identifier{database}.Sanitize()
		exec(t, "GRANT "+grant+" TO "+role)
		start(t, excess)
		exec(t, "REVOKE "+grant+" FROM "+role)
	})
	t.Run("missing app write", func(t *testing.T) {
		for _, privilege := range []string{"INSERT (package) ON worker_apps", "UPDATE (deleted_at) ON worker_apps"} {
			exec(t, "REVOKE "+privilege+" FROM "+role)
			start(t, missing)
			exec(t, "GRANT "+privilege+" TO "+role)
		}
	})
	t.Run("missing pool catalog write", func(t *testing.T) {
		exec(t, "REVOKE INSERT (profile_generation) ON worker_pool_assignments FROM "+role)
		service := start(t, "")
		if err := service.RequirePoolAssignmentWrites(ctx); err == nil || !strings.Contains(err.Error(), missing) {
			t.Fatalf("pool catalog started without all insert columns: %v", err)
		}
		exec(t, "GRANT INSERT (profile_generation) ON worker_pool_assignments TO "+role)
	})
	t.Run("effective role membership", func(t *testing.T) {
		var canCreateRole bool
		if err := owner.QueryRow(ctx, "SELECT (rolsuper OR rolcreaterole) AND "+
			"pg_catalog.current_setting('server_version_num')::int >= 160000 FROM pg_catalog.pg_roles WHERE rolname = current_user").
			Scan(&canCreateRole); err != nil {
			t.Fatal(err)
		}
		if !canCreateRole {
			t.Skip("PostgreSQL 16 or later and a fixture role with CREATEROLE are required for membership options")
		}
		group := pgx.Identifier{"acl_group_" + suffix}.Sanitize()
		bridge := pgx.Identifier{"acl_bridge_" + suffix}.Sanitize()
		exec(t, "CREATE ROLE "+group)
		exec(t, "CREATE ROLE "+bridge)
		defer func() {
			exec(t, "REVOKE UPDATE (name) ON worker_apps FROM "+group)
			exec(t, "DROP ROLE "+bridge)
			exec(t, "DROP ROLE "+group)
		}()
		exec(t, "GRANT UPDATE (name) ON worker_apps TO "+group)

		exec(t, "GRANT "+group+" TO "+role+" WITH INHERIT FALSE, SET FALSE")
		start(t, "")
		exec(t, "GRANT "+group+" TO "+role+" WITH INHERIT TRUE, SET FALSE")
		start(t, excess)
		exec(t, "REVOKE "+group+" FROM "+role)

		exec(t, "GRANT "+group+" TO "+bridge+" WITH INHERIT FALSE, SET TRUE")
		exec(t, "GRANT "+bridge+" TO "+role+" WITH INHERIT FALSE, SET TRUE")
		start(t, excess)
		exec(t, "REVOKE UPDATE (name) ON worker_apps FROM "+group)
		exec(t, "ALTER ROLE "+group+" CREATEROLE")
		start(t, excess)
	})
	start(t, "")
}
