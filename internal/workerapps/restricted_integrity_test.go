package workerapps

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/imprun/worker-platform/internal/platform"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
)

func TestRestrictedAppGuardIntegrityPostgres(t *testing.T) {
	owner, dev := newGuardIntegrityFixture(t, nil)
	const guard = "worker_apps_guard_retirement()"
	const trigger = "worker_apps_retirement_guard"
	const enable = "; ALTER TABLE worker_apps ENABLE ALWAYS TRIGGER " + trigger
	var fk string
	if err := owner.QueryRow(t.Context(), `SELECT conname FROM pg_catalog.pg_constraint
		WHERE contype = 'f' AND conrelid = 'worker_app_production_releases'::regclass
			AND confrelid = 'worker_apps'::regclass`).Scan(&fk); err != nil {
		t.Fatal(err)
	}
	fk = pgx.Identifier{fk}.Sanitize()
	dropFK := "ALTER TABLE worker_app_production_releases DROP CONSTRAINT " + fk + "; "
	addFK := "ALTER TABLE worker_app_production_releases ADD CONSTRAINT " + fk
	const reference = " FOREIGN KEY (organization_id, project_id, app_id) REFERENCES worker_apps "

	tests := []struct {
		name, change, restore string
	}{
		{
			"same name and options, different function body",
			"CREATE OR REPLACE FUNCTION " + guard + " RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER " +
				"SET search_path = pg_catalog, pg_temp AS $fixture$ BEGIN RETURN NEW; END; $fixture$",
			restrictedSchemaSQL,
		},
		{
			"same function body, wrong volatility",
			"ALTER FUNCTION " + guard + " STABLE",
			restrictedSchemaSQL,
		},
		{
			"only fires for one column",
			"CREATE OR REPLACE TRIGGER " + trigger + " BEFORE UPDATE OF deletion_request ON worker_apps " +
				"FOR EACH ROW EXECUTE FUNCTION " + guard + enable,
			restrictedSchemaSQL,
		},
		{
			"conditional trigger",
			"CREATE OR REPLACE TRIGGER " + trigger + " BEFORE UPDATE ON worker_apps " +
				"FOR EACH ROW WHEN (FALSE) EXECUTE FUNCTION " + guard + enable,
			restrictedSchemaSQL,
		},
		{
			"same arity, wrong referenced key",
			"ALTER TABLE worker_apps ADD UNIQUE (organization_id, project_id, name); " +
				dropFK + addFK + reference + "(organization_id, project_id, name)",
			dropFK + addFK + reference + "(organization_id, project_id, app_id)",
		},
		{
			"same arity, wrong referencing key",
			dropFK + addFK + " FOREIGN KEY (organization_id, project_id, promotion_id)" +
				" REFERENCES worker_apps (organization_id, project_id, app_id)",
			dropFK + addFK + reference + "(organization_id, project_id, app_id)",
		},
		{
			"Actor evidence has the wrong data type",
			"ALTER TABLE worker_apps ALTER COLUMN retirement_actor TYPE text USING retirement_actor::text",
			"ALTER TABLE worker_apps ALTER COLUMN retirement_actor TYPE jsonb USING retirement_actor::jsonb",
		},
		{
			"Actor evidence is no longer nullable",
			"ALTER TABLE worker_apps ALTER COLUMN retirement_actor SET NOT NULL",
			"ALTER TABLE worker_apps ALTER COLUMN retirement_actor DROP NOT NULL",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := checkRestrictedAppSchema(t.Context(), dev, false); err != nil {
				t.Fatalf("prepared schema did not start: %v", err)
			}
			execGuardFixture(t, owner, test.change)
			if err := checkRestrictedAppSchema(t.Context(), dev, false); err == nil {
				t.Error("restricted startup accepted the invalid retirement schema")
			}
			execGuardFixture(t, owner, test.restore)
			if err := checkRestrictedAppSchema(t.Context(), dev, false); err != nil {
				t.Fatalf("restored schema did not start: %v", err)
			}
		})
	}
}

func TestRestrictedAppRetirementReservationWinsPostgres(t *testing.T) {
	testRestrictedAppRetirementOrdering(t, true)
}

func TestRestrictedAppRetirementReleaseWinsPostgres(t *testing.T) {
	testRestrictedAppRetirementOrdering(t, false)
}

func testRestrictedAppRetirementOrdering(t *testing.T, reserveFirst bool) {
	t.Helper()
	gate := &retirementCommitGate{waiting: make(chan uint32, 1), resume: make(chan struct{})}
	owner, dev := newGuardIntegrityFixture(t, gate)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	kube := fake.NewSimpleDynamicClient(runtime.NewScheme())
	service, err := NewRestrictedService(ctx, dev, kube, func(context.Context, ProjectScope, string) (DevelopmentTarget, error) {
		return DevelopmentTarget{Namespace: "development"}, nil
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	scope := ProjectScope{OrganizationID: "org", ProjectID: "project"}
	ns := "production"
	target := ProductionTarget{
		Namespace: ns, Domain: "production.example.test", AssignmentID: "approved", Profile: "profile",
		Gateway: platform.GatewayRef{ObjectName: platform.ObjectName{Namespace: ns, Name: "private"}, SectionName: "https"},
		Router:  platform.RouterRef{ObjectName: platform.ObjectName{Namespace: ns, Name: "router"}, Port: 443},
		Pin: platform.ProductionReleasePin{
			Profile:    platform.ObjectPin{UID: "profile-uid", Generation: 1},
			WorkerPool: platform.ObjectPin{UID: "pool-uid", Generation: 1}, GatewayUID: "gateway-uid",
		},
	}
	production, err := NewProductionReleaseService(ctx, owner, kube, scope, target)
	if err != nil {
		t.Fatal(err)
	}
	app := "app-" + strings.Repeat("a", 36)
	if _, err := dev.Exec(ctx, `INSERT INTO worker_apps (organization_id, project_id, app_id, name, profile, package)
		VALUES ('org', 'project', $1, 'app', 'profile', '{}')`, app); err != nil {
		t.Fatal(err)
	}
	selection, err := production.Target(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	request := ProductionReleaseRequest{
		BuildUUID: "22222222-2222-4222-8222-222222222222", Source: strings.Repeat("1", 64),
		Package:      PackageChoice{Repository: "registry.example.test/app", Digest: "sha256:" + strings.Repeat("2", 64)},
		AssignmentID: selection.AssignmentID, TargetRevision: selection.TargetRevision,
	}

	authorizing, approve := make(chan string, 1), make(chan struct{})
	type deleteResult struct {
		removed bool
		err     error
	}
	deletion := make(chan deleteResult, 1)
	startDelete := func(callCtx context.Context) {
		go func() {
			removed, err := service.Delete(callCtx, scope, app, func(id string) error {
				authorizing <- id
				select {
				case <-approve:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			})
			deletion <- deleteResult{removed: removed, err: err}
		}()
	}
	type prepareResult struct {
		status ProductionReleaseStatus
		err    error
	}
	promotion := make(chan prepareResult, 1)
	startPrepare := func(callCtx context.Context) {
		go func() {
			status, err := production.Prepare(callCtx, app, "11111111-1111-4111-8111-111111111111", request)
			promotion <- prepareResult{status: status, err: err}
		}()
	}
	pauseCommit := context.WithValue(ctx, retirementCommitTestKey{}, true)
	if reserveFirst {
		startDelete(pauseCommit)
	} else {
		startPrepare(pauseCommit)
	}
	var firstPID uint32
	select {
	case firstPID = <-gate.waiting:
	case result := <-deletion:
		t.Fatalf("Dev Delete stopped before holding the app row lock: %v", result.err)
	case result := <-promotion:
		t.Fatalf("Production Prepare stopped before holding the app row lock: %v", result.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if reserveFirst {
		startPrepare(ctx)
	} else {
		startDelete(ctx)
	}
	for {
		select {
		case result := <-deletion:
			t.Fatalf("Dev Delete returned before the app row lock was released: %v", result.err)
		case result := <-promotion:
			t.Fatalf("Production Prepare returned before the app row lock was released: %v", result.err)
		default:
		}
		var waiting bool
		if err := owner.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_stat_activity
			WHERE $1 = ANY(pg_catalog.pg_blocking_pids(pid))
		)`, int32(firstPID)).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(gate.resume)
	if !reserveFirst {
		select {
		case result := <-promotion:
			if result.err != nil || result.status.ReleaseID == "" {
				t.Fatalf("Production Prepare did not commit a release: %v", result.err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case id := <-authorizing:
			t.Fatalf("Dev requested Platform authorization for a retained app with reservation %q", id)
		case result := <-deletion:
			if result.removed || !errors.Is(result.err, ErrProductionReleaseRetained) {
				t.Fatalf("Dev Delete did not observe the committed release: %v", result.err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return
	}
	select {
	case id := <-authorizing:
		if id == "" {
			t.Fatal("Platform authorization received no committed reservation ID")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case result := <-promotion:
		if !errors.Is(result.err, ErrDeletionPending) {
			t.Fatalf("Production Prepare did not observe the committed Dev reservation: %v", result.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(approve)
	select {
	case result := <-deletion:
		if !result.removed || result.err != nil {
			t.Fatalf("authorized Dev deletion did not remove the app: %v", result.err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

type retirementCommitTestKey struct{}

type retirementCommitGate struct {
	waiting chan uint32
	resume  chan struct{}
}

func (g *retirementCommitGate) TraceQueryStart(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if data.SQL != "commit" || ctx.Value(retirementCommitTestKey{}) != true {
		return ctx
	}
	g.waiting <- conn.PgConn().PID()
	select {
	case <-g.resume:
	case <-ctx.Done():
	}
	return ctx
}

func (*retirementCommitGate) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func newGuardIntegrityFixture(t *testing.T, tracer pgx.QueryTracer) (*pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	ownerDSN, devDSN := restrictedFixtureDSNs(t)
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("worker_guard_test_%x", suffix)
	owner := guardIntegrityPool(t, ownerDSN, schema, tracer)
	execGuardFixture(t, owner, "CREATE SCHEMA "+schema)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := owner.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	if err := ProvisionRestricted(t.Context(), owner); err != nil {
		t.Fatal(err)
	}
	dev := guardIntegrityPool(t, devDSN, schema, tracer)
	var role string
	if err := dev.QueryRow(t.Context(), "SELECT current_user").Scan(&role); err != nil {
		t.Fatal(err)
	}
	role = pgx.Identifier{role}.Sanitize()
	execGuardFixture(t, owner, "GRANT USAGE ON SCHEMA "+schema+" TO "+role)
	execGuardFixture(t, owner, "GRANT SELECT ON worker_apps, worker_pool_assignments TO "+role)
	execGuardFixture(t, owner, "GRANT INSERT (organization_id, project_id, app_id, name, profile, package), "+
		"UPDATE (deletion_request, deleted_at) ON worker_apps TO "+role)
	execGuardFixture(t, owner, "GRANT INSERT (organization_id, project_id, worker_pool_id, assignment_id, profile, profile_uid, profile_generation) "+
		"ON worker_pool_assignments TO "+role)
	return owner, dev
}

func guardIntegrityPool(t *testing.T, dsn, schema string, tracer pgx.QueryTracer) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid isolated PostgreSQL fixture configuration")
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	config.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func execGuardFixture(t *testing.T, db *pgxpool.Pool, statement string) {
	t.Helper()
	if _, err := db.Exec(t.Context(), statement); err != nil {
		t.Fatal(err)
	}
}
