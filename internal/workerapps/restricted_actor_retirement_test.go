package workerapps

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/imprun/worker-platform/internal/platform"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
)

func TestRestrictedAppActorRetirementPrivilegesPostgres(t *testing.T) {
	owner, dev := newGuardIntegrityFixture(t, nil)
	ctx := t.Context()
	var login string
	if err := dev.QueryRow(ctx, "SELECT current_user").Scan(&login); err != nil {
		t.Fatal(err)
	}
	role := pgx.Identifier{login}.Sanitize()
	kube := fake.NewSimpleDynamicClient(runtime.NewScheme())
	target := func(context.Context, ProjectScope, string) (DevelopmentTarget, error) {
		return DevelopmentTarget{Namespace: "development"}, nil
	}
	if _, err := NewRestrictedService(ctx, dev, kube, target, false); err != nil {
		t.Fatalf("Actor disabled with the existing write grants: %v", err)
	}
	if _, err := NewRestrictedService(ctx, dev, kube, target, true); err == nil || !strings.Contains(err.Error(), "missing required PostgreSQL column writes") {
		t.Fatalf("Actor enabled without its exact UPDATE grant: %v", err)
	}

	execGuardFixture(t, owner, "REVOKE SELECT ON worker_apps FROM "+role)
	execGuardFixture(t, owner, "GRANT SELECT ("+appColumns+", organization_id, deleted_at) ON worker_apps TO "+role)
	if _, err := NewRestrictedService(ctx, dev, kube, target, false); err == nil {
		t.Fatal("Actor disabled but retirement_actor was not readable")
	}
	execGuardFixture(t, owner, "GRANT SELECT (retirement_actor) ON worker_apps TO "+role)
	if _, err := NewRestrictedService(ctx, dev, kube, target, false); err != nil {
		t.Fatalf("Actor disabled with exact read access: %v", err)
	}
	execGuardFixture(t, owner, "GRANT UPDATE (retirement_actor) ON worker_apps TO "+role)
	service, err := NewRestrictedService(ctx, dev, kube, target, true)
	if err != nil {
		t.Fatalf("Actor enabled with exact grants: %v", err)
	}
	if err := service.RequirePoolAssignmentWrites(ctx); err != nil {
		t.Fatalf("Worker pool writes should coexist with the Actor grant: %v", err)
	}
	if _, err := NewRestrictedService(ctx, dev, kube, target, false); err == nil || !strings.Contains(err.Error(), "protected or excessive PostgreSQL privileges") {
		t.Fatalf("Actor disabled accepted the unnecessary UPDATE grant: %v", err)
	}
	if _, err := dev.Exec(ctx, `INSERT INTO worker_apps
		(organization_id, project_id, app_id, name, profile, package, retirement_actor)
		VALUES ('org', 'project', 'app', 'app', 'profile', '{}', '{}')`); pgErrorCode(err) != "42501" {
		t.Fatalf("restricted role INSERTed retirement_actor: %v", err)
	}
	execGuardFixture(t, owner, "GRANT INSERT (retirement_actor) ON worker_apps TO "+role)
	if _, err := NewRestrictedService(ctx, dev, kube, target, true); err == nil || !strings.Contains(err.Error(), "protected or excessive PostgreSQL privileges") {
		t.Fatalf("Actor enabled accepted the unnecessary INSERT grant: %v", err)
	}
}

func TestRestrictedAppActorRetirementGuardPostgres(t *testing.T) {
	owner, dev := newGuardIntegrityFixture(t, nil)
	ctx := t.Context()
	var login string
	if err := dev.QueryRow(ctx, "SELECT current_user").Scan(&login); err != nil {
		t.Fatal(err)
	}
	execGuardFixture(t, owner, `INSERT INTO worker_apps (organization_id, project_id, app_id, name, profile, package)
		VALUES ('org', 'project', 'free-app', 'free', 'profile', '{}'), ('org', 'project', 'retained-app', 'retained', 'profile', '{}')`)
	execGuardFixture(t, owner, `INSERT INTO worker_app_production_releases
		(release_id, organization_id, project_id, app_id, promotion_id, snapshot)
		VALUES ('release', 'org', 'project', 'retained-app', 'promotion', '{}')`)
	t.Run("upgrade preserves existing app and release", func(t *testing.T) {
		execGuardFixture(t, owner, "ALTER TABLE worker_apps DROP COLUMN retirement_actor")
		if err := checkRestrictedAppSchema(t.Context(), dev, false); err == nil {
			t.Fatal("started with the pre-Actor schema")
		}
		for range 2 {
			if err := ProvisionRestricted(t.Context(), owner); err != nil {
				t.Fatal(err)
			}
		}
		if err := checkRestrictedAppSchema(t.Context(), dev, false); err != nil {
			t.Fatalf("upgraded Actor-disabled role failed startup: %v", err)
		}
		var preserved bool
		err := owner.QueryRow(t.Context(), `SELECT EXISTS (
			SELECT 1 FROM worker_apps app
			JOIN worker_app_production_releases release USING (organization_id, project_id, app_id)
			WHERE app.app_id = 'retained-app' AND release.release_id = 'release'
				AND app.retirement_actor IS NULL
		)`).Scan(&preserved)
		if err != nil || !preserved {
			t.Fatalf("pre-Actor app or retained release changed during provisioning: %v", err)
		}
	})
	execGuardFixture(t, owner, "GRANT UPDATE (retirement_actor) ON worker_apps TO "+pgx.Identifier{login}.Sanitize())

	proof := platform.OwnedActiveActor{
		Atespace: "dev", Name: "wp-app-" + strings.Repeat("a", 36) + "-" + strings.Repeat("b", 18),
		UID: "11111111-1111-4111-8111-111111111111", WorkerUID: "dev-worker-uid", WorkerNamespace: "dev-worker-namespace",
	}
	const updateProof = "UPDATE worker_apps SET retirement_actor = $1 WHERE app_id = $2"
	if _, err := dev.Exec(ctx, updateProof, proof, "retained-app"); !errors.Is(retirementWriteError(err), ErrProductionReleaseRetained) {
		t.Fatalf("protected production release did not block Actor evidence: %v", err)
	}
	const actorConstraint = "worker_apps_retirement_actor"
	reject := func(t *testing.T, query string, args ...any) {
		t.Helper()
		_, err := dev.Exec(ctx, query, args...)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != actorConstraint {
			t.Fatalf("invalid retirement transition was not rejected by the Actor guard: %v", err)
		}
	}
	reject(t, updateProof, proof, "free-app")
	execGuardFixture(t, dev, "UPDATE worker_apps SET deletion_request = 'reservation' WHERE app_id = 'free-app'")
	if _, err := dev.Exec(ctx, updateProof, proof, "free-app"); err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name, statement string
	}{
		{"clear evidence", "retirement_actor = NULL"},
		{"substitute Worker UID", "retirement_actor = jsonb_set(retirement_actor, '{workerUid}', '\"other-worker\"')"},
		{"substitute Worker namespace", "retirement_actor = jsonb_set(retirement_actor, '{workerNamespace}', '\"other-namespace\"')"},
		{"substitute ATE space", "retirement_actor = jsonb_set(retirement_actor, '{atespace}', '\"other-space\"')"},
		{"substitute Actor with the same name", "retirement_actor = jsonb_set(retirement_actor, '{uid}', '\"22222222-2222-4222-8222-222222222222\"')"},
		{"clear reservation", "deletion_request = ''"},
		{"replace reservation", "deletion_request = 'another-reservation'"},
		{"complete without clearing reservation", "deleted_at = CURRENT_TIMESTAMP"},
	} {
		t.Run(test.name, func(t *testing.T) {
			reject(t, "UPDATE worker_apps SET "+test.statement+" WHERE app_id = 'free-app'")
		})
	}
	otherWorker := proof
	otherWorker.Name = "wp-app-" + strings.Repeat("c", 36) + "-" + strings.Repeat("d", 18)
	reject(t, updateProof, otherWorker, "free-app")
	refreshed := proof
	refreshed.Name = "wp-app-" + strings.Repeat("a", 36) + "-" + strings.Repeat("e", 18)
	refreshed.UID = "33333333-3333-4333-8333-333333333333"
	if _, err := dev.Exec(ctx, updateProof, refreshed, "free-app"); err != nil {
		t.Fatalf("new active Actor from the same Worker was rejected: %v", err)
	}
	execGuardFixture(t, dev, "UPDATE worker_apps SET deleted_at = CURRENT_TIMESTAMP, deletion_request = '' WHERE app_id = 'free-app'")
	var persisted platform.OwnedActiveActor
	err := dev.QueryRow(ctx, "SELECT retirement_actor FROM worker_apps WHERE app_id = 'free-app'").Scan(&persisted)
	if err != nil || persisted != refreshed {
		t.Fatalf("completion did not preserve the exact Actor identity: %+v, %v", persisted, err)
	}
	reject(t, updateProof, proof, "free-app")
	reject(t, "UPDATE worker_apps SET deleted_at = NULL WHERE app_id = 'free-app'")
}

func pgErrorCode(err error) string {
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return ""
	}
	return pgErr.Code
}
