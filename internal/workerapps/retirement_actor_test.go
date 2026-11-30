package workerapps

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/imprun/worker-platform/internal/platform"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
)

func newRetirementWorker(namespace, name, owner string) *unstructured.Unstructured {
	revision := strings.Repeat("a", 64)
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": workerResource.GroupVersion().String(), "kind": "HTTPWorker",
		"metadata": map[string]any{"name": name, "namespace": namespace, "uid": "worker-uid",
			"generation": int64(1), "resourceVersion": "17", "annotations": map[string]any{appOwnerAnnotation: owner}},
		"spec": map[string]any{"profile": "arm64"},
		"status": map[string]any{"active": map[string]any{"generation": int64(1), "revision": revision,
			"actor": "wp-" + name + "-" + revision[:18], "atespace": "fixture-dev",
			"route": namespace + "/" + name, "actorUID": "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}},
	}}
}

func TestActiveDevelopmentActorExcludesProductionJobsAndInvalidGeneration(t *testing.T) {
	worker := newRetirementWorker("development", "app-1", "exact-app-owner")
	active, err := activeDevelopmentActor(worker, "fixture-dev")
	if err != nil || active.WorkerUID != "worker-uid" || active.WorkerNamespace != "development" {
		t.Fatalf("active reference was not bound to the worker: %+v, %v", active, err)
	}
	for field, value := range map[string]any{"jobEnabled": true, "productionRelease": map[string]any{"pin": "set"}} {
		candidate := worker.DeepCopy()
		if err := unstructured.SetNestedField(candidate.Object, value, "spec", field); err != nil {
			t.Fatal(err)
		}
		ref, err := activeDevelopmentActor(candidate, "fixture-dev")
		if err != nil || ref != (platform.OwnedActiveActor{}) {
			t.Fatalf("%s must be excluded from automatic Actor retirement: %+v, %v", field, ref, err)
		}
	}
	worker.SetGeneration(2)
	if ref, err := activeDevelopmentActor(worker, "fixture-dev"); err != nil || ref != active {
		t.Fatalf("a pending update must preserve the last published Actor proof: %+v, %v", ref, err)
	}
	worker.SetGeneration(0)
	if _, err := activeDevelopmentActor(worker, "fixture-dev"); !errors.Is(err, ErrDeploymentChanged) {
		t.Fatalf("an invalid generation must not retire an Actor: %v", err)
	}
}

func TestWorkerAppPostgresActiveActorRetirement(t *testing.T) {
	dsn := os.Getenv("WORKER_APP_TEST_DSN")
	if dsn == "" {
		t.Skip("WORKER_APP_TEST_DSN must name an isolated PostgreSQL database")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("create isolated PostgreSQL test pool")
	}
	t.Cleanup(pool.Close)
	assertActiveActorRetirement(t, pool, pool, func(ctx context.Context, client *fake.FakeDynamicClient, resolve TargetResolver) (*Service, error) {
		return NewService(ctx, pool, client, resolve)
	})
}

func TestRestrictedAppActiveActorRetirementPostgres(t *testing.T) {
	owner, dev := newGuardIntegrityFixture(t, nil)
	var role string
	if err := dev.QueryRow(t.Context(), "SELECT current_user").Scan(&role); err != nil {
		t.Fatal(err)
	}
	execGuardFixture(t, owner, "GRANT UPDATE (retirement_actor) ON worker_apps TO "+pgx.Identifier{role}.Sanitize())
	assertActiveActorRetirement(t, owner, dev, func(ctx context.Context, client *fake.FakeDynamicClient, resolve TargetResolver) (*Service, error) {
		return NewRestrictedService(ctx, dev, client, resolve, true)
	})
}

func assertActiveActorRetirement(t *testing.T, ownerPool, appPool *pgxpool.Pool,
	openService func(context.Context, *fake.FakeDynamicClient, TargetResolver) (*Service, error),
) {
	t.Helper()
	ctx := t.Context()
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		t.Fatal(err)
	}
	scope := ProjectScope{OrganizationID: "worker-retirement-" + hex.EncodeToString(random[:]), ProjectID: "fixture"}
	const appID = "app-fixture"
	const namespace = "dev-worker"
	name, owner, err := deploymentIdentity(scope.OrganizationID, scope.ProjectID, appID)
	if err != nil {
		t.Fatal(err)
	}
	worker := newRetirementWorker(namespace, name, owner)
	routes := schema.GroupVersionResource{Group: platform.GatewayAPI, Version: "v1", Resource: "httproutes"}
	client := fake.NewSimpleDynamicClient(runtime.NewScheme(), worker, &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": routes.GroupVersion().String(), "kind": "HTTPRoute",
		"metadata": map[string]any{"name": name, "namespace": namespace},
	}})
	target := DevelopmentTarget{Namespace: namespace, RetirementSpace: "fixture-dev"}
	actorCalls := 0
	retire := func(_ context.Context, actor platform.OwnedActiveActor) (bool, error) {
		actorCalls++
		if actor.Name != "wp-"+name+"-"+strings.Repeat("a", 18) || actor.UID != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
			t.Fatalf("retirement lost the durable Actor identity: %+v", actor)
		}
		if actorCalls == 1 {
			return false, context.DeadlineExceeded
		}
		return actorCalls == 3, nil
	}
	target.RetireActor = retire
	resolve := func(context.Context, ProjectScope, string) (DevelopmentTarget, error) { return target, nil }
	service, err := openService(ctx, client, resolve)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appPool.Exec(ctx, `INSERT INTO worker_apps (organization_id, project_id, app_id, name, profile, package)
		VALUES ($1, $2, $3, 'Fixture', 'arm64', '{}')`, scope.OrganizationID, scope.ProjectID, appID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := ownerPool.Exec(cleanup, "DELETE FROM worker_apps WHERE organization_id = $1", scope.OrganizationID); err != nil {
			t.Error(err)
		}
	})
	t.Run("retained Production release", func(t *testing.T) {
		releaseID := scope.OrganizationID + "-release"
		if _, err := ownerPool.Exec(ctx, `INSERT INTO worker_app_production_releases
			(release_id, organization_id, project_id, app_id, promotion_id, snapshot)
			VALUES ($1, $2, $3, $4, 'fixture-promotion', '{}')`,
			releaseID, scope.OrganizationID, scope.ProjectID, appID); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := ownerPool.Exec(cleanup, "DELETE FROM worker_app_production_releases WHERE release_id = $1", releaseID); err != nil {
				t.Error(err)
			}
		})
		started := len(client.Actions())
		done, err := service.Delete(ctx, scope, appID, func(string) error {
			t.Error("called Platform after a retained Production release")
			return nil
		})
		if done || !errors.Is(err, ErrProductionReleaseRetained) || len(client.Actions()) != started || actorCalls != 0 {
			t.Fatalf("retained release did not prevent retirement side effects: done=%t, err=%v", done, err)
		}
	})
	approved := func(string) error { return nil }
	assertRetirement := func(wantDone bool, wantErr error) {
		t.Helper()
		done, err := service.Delete(ctx, scope, appID, approved)
		if done != wantDone || !errors.Is(err, wantErr) {
			t.Fatalf("retirement done=%v, err=%v; want %v, %v", done, err, wantDone, wantErr)
		}
	}
	assertRetirement(false, nil) // Persist before removing the source of ownership evidence.
	var saved platform.OwnedActiveActor
	readActorJournal := func() {
		t.Helper()
		if err := appPool.QueryRow(ctx, `SELECT retirement_actor FROM worker_apps
			WHERE organization_id = $1 AND project_id = $2 AND app_id = $3`,
			scope.OrganizationID, scope.ProjectID, appID).Scan(&saved); err != nil {
			t.Fatal(err)
		}
	}
	readActorJournal()
	if saved.WorkerUID != string(worker.GetUID()) || saved.Name == "" {
		t.Fatalf("ownership was not durably recorded: %+v", saved)
	}
	workers := client.Resource(workerResource).Namespace(namespace)
	replacement := worker.DeepCopy()
	replacement.SetUID("replacement-worker-uid")
	if _, err := workers.Update(ctx, replacement, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	assertRetirement(false, ErrDeploymentChanged)
	if live, err := workers.Get(ctx, name, metav1.GetOptions{}); err != nil || live.GetUID() != replacement.GetUID() {
		t.Fatalf("retirement changed a replacement Worker: %v", err)
	}
	replacement = worker.DeepCopy()
	if err := unstructured.SetNestedField(replacement.Object, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "status", "active", "actorUID"); err != nil {
		t.Fatal(err)
	}
	if _, err := workers.Update(ctx, replacement, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	assertRetirement(false, ErrDeploymentChanged)
	if _, err := workers.Update(ctx, worker, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	assertRetirement(false, nil) // Remove the HTTPWorker.
	service, err = openService(ctx, client, resolve)
	if err != nil {
		t.Fatal(err)
	}
	assertRetirement(false, nil) // The route survives independently in the fake client.
	if actorCalls != 0 {
		t.Fatal("Actor removal started before the route disappeared")
	}
	if err := client.Resource(routes).Namespace(namespace).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	target.RetireActor = nil
	assertRetirement(false, ErrRetirementUnavailable) // A rollout cannot silently drop prepared ownership.
	target.RetireActor = retire
	assertRetirement(false, ErrRetirementUnavailable) // A failed Control RPC keeps the durable journal.
	beforeTimeout := saved
	readActorJournal()
	if saved != beforeTimeout {
		t.Fatalf("Actor identity changed after the timeout: %+v, want %+v", saved, beforeTimeout)
	}
	assertRetirement(false, nil)
	assertRetirement(true, nil)
	assertRetirement(true, nil)
	if actorCalls != 3 {
		t.Fatalf("unexpected Actor retirement calls: %d", actorCalls)
	}
	t.Run("record from another app after Worker disappears", func(t *testing.T) {
		// Seed an old journal as the fixture owner. The runtime must still bind
		// its Actor name to the app that owns this row before contacting ATE.
		const otherApp = "another-app-fixture"
		if _, err := ownerPool.Exec(ctx, `INSERT INTO worker_apps
			(organization_id, project_id, app_id, name, profile, package, deletion_request, retirement_actor)
			VALUES ($1, $2, $3, 'Other fixture', 'arm64', '{}', 'fixture-reservation', $4)`,
			scope.OrganizationID, scope.ProjectID, otherApp, saved); err != nil {
			t.Fatal(err)
		}
		done, err := service.Delete(ctx, scope, otherApp, approved)
		if done || !errors.Is(err, ErrDeploymentChanged) || actorCalls != 3 {
			t.Fatalf("runtime accepted another app's Actor journal: done=%t, err=%v", done, err)
		}
	})
}
