package workerapps

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/imprun/worker-platform/internal/apppackage"
	"github.com/imprun/worker-platform/internal/platform"
	"github.com/jackc/pgx/v5/pgxpool"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	kubetesting "k8s.io/client-go/testing"
)

type productionTestAPI struct{ calls int }

func (api *productionTestAPI) Target(_ context.Context, appID string) (ProductionReleaseTarget, error) {
	api.calls++
	return ProductionReleaseTarget{
		OrganizationID: "org", ProjectID: "project", AppID: appID,
		AssignmentID: "approved", TargetRevision: strings.Repeat("1", 64),
	}, nil
}

func (api *productionTestAPI) Prepare(context.Context, string, string, ProductionReleaseRequest) (ProductionReleaseStatus, error) {
	api.calls++
	return ProductionReleaseStatus{ReleaseID: "wpr-example", State: releasePreparing}, nil
}

func (api *productionTestAPI) Get(context.Context, string, string) (ProductionReleaseStatus, error) {
	api.calls++
	return ProductionReleaseStatus{}, ErrDeploymentNotFound
}

func TestProductionReleaseHandlerRequiresServicePrincipalAndExactProject(t *testing.T) {
	token := strings.Repeat("x", 32)
	api := &productionTestAPI{}
	handler := productionReleaseHandler(api, ProjectScope{OrganizationID: "org", ProjectID: "project"}, token)
	for _, tc := range []struct {
		project, body string
		auth          []string
		want          int
	}{
		{"project", "{}", nil, http.StatusUnauthorized},
		{"project", "{}", []string{"Bearer regular-user"}, http.StatusUnauthorized},
		{"project", "{}", []string{"Bearer " + token, "Bearer another"}, http.StatusUnauthorized},
		{"other", "{}", []string{"Bearer " + token}, http.StatusForbidden},
		{"project", `{"url":"https://unsafe.example.test"}`, []string{"Bearer " + token}, http.StatusBadRequest},
		{"project", "{}", []string{"Bearer " + token}, http.StatusAccepted},
	} {
		path := "/projects/" + tc.project + "/worker-apps/app/environments/production/releases/promotion"
		request := httptest.NewRequest(http.MethodPut, path, strings.NewReader(tc.body))
		for _, auth := range tc.auth {
			request.Header.Add("Authorization", auth)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != tc.want {
			t.Fatalf("expected status %d, got %d", tc.want, response.Code)
		}
	}
	if api.calls != 1 {
		t.Fatalf("unexpected production service calls: %d", api.calls)
	}
}

func TestProductionReleaseTargetHandlerReturnsOnlyScopedSelection(t *testing.T) {
	token := strings.Repeat("x", 32)
	api := &productionTestAPI{}
	handler := productionReleaseHandler(api, ProjectScope{OrganizationID: "org", ProjectID: "project"}, token)
	const suffix = "/worker-apps/app-selected/environments/production/target"
	for _, tc := range []struct {
		project, auth string
		want          int
	}{
		{"project", "Bearer regular-user", http.StatusUnauthorized},
		{"other", "Bearer " + token, http.StatusForbidden},
		{"project", "Bearer " + token, http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, "/projects/"+tc.project+suffix, nil)
		req.Header.Set("Authorization", tc.auth)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != tc.want {
			t.Fatalf("expected status %d, got %d", tc.want, res.Code)
		}
		if tc.want == http.StatusOK {
			want := `{"organizationId":"org","projectId":"project","appId":"app-selected","workerPoolAssignmentId":"approved","targetRevision":"` + strings.Repeat("1", 64) + `"}`
			if strings.TrimSpace(res.Body.String()) != want || res.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("unexpected target response: %s", res.Body)
			}
		}
	}
	if api.calls != 1 {
		t.Fatalf("unexpected production target lookups: %d", api.calls)
	}
}

func TestProductionTargetRevisionBindsResourcePins(t *testing.T) {
	target := ProductionTarget{
		Namespace: "isolated", Domain: "workers.prod.test", AssignmentID: "approved", Profile: "profile",
		Gateway: platform.GatewayRef{ObjectName: platform.ObjectName{Namespace: "isolated", Name: "private"}, SectionName: "https"},
		Router:  platform.RouterRef{ObjectName: platform.ObjectName{Namespace: "isolated", Name: "router"}, Port: 443},
		Pin: platform.ProductionReleasePin{
			Profile:    platform.ObjectPin{UID: "profile", Generation: 1},
			WorkerPool: platform.ObjectPin{UID: "pool", Generation: 1}, GatewayUID: "gateway",
		},
	}
	first, err := target.revision()
	if err != nil || !releaseRevision.MatchString(first) {
		t.Fatalf("wrong target revision format: %v", err)
	}
	second, err := target.revision()
	if err != nil || second != first {
		t.Fatal("same target produced a different revision")
	}
	for _, change := range []func(*ProductionTarget){
		func(target *ProductionTarget) { target.Pin.Profile.Generation++ },
		func(target *ProductionTarget) { target.Pin.WorkerPool.Generation++ },
		func(target *ProductionTarget) { target.Pin.GatewayUID = "gateway-replaced" },
		func(target *ProductionTarget) { target.Router.Port = 8443 },
	} {
		changed := target
		change(&changed)
		if revision, err := changed.revision(); err != nil || revision == first {
			t.Fatal("changed target retained its previous revision")
		}
	}
}

func TestProductionRouteProbeVerifiesRuntimeEvidenceBeforeExecutingApp(t *testing.T) {
	revision, digest := strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64)
	for _, tc := range []struct {
		name        string
		deployProof string
		want        bool
	}{
		{"matching", revision, true},
		{"missing", "", false},
		{"wrong", strings.Repeat("9", 64), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || r.Method != http.MethodPost || r.URL.Path != "/invoke" || string(body) != "{" ||
					r.Header.Get("Authorization") != "" || r.Header.Get(apppackage.ExecutionRevisionHeader) != "" {
					t.Error("unexpected request to the private route")
				}
				if tc.deployProof != "" {
					w.Header().Set(apppackage.ExecutionRevisionHeader, tc.deployProof)
				}
				w.Header().Set("X-Imprun-Worker-Package-Digest", digest)
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer server.Close()
			s := ProductionReleaseService{probe: server.Client()}
			if s.probeProductionRoute(t.Context(), server.URL+"/invoke", revision, digest) != tc.want {
				t.Fatal("wrong production readiness result")
			}
		})
	}
}

func TestProductionReleaseRetainsReadyTargetOnlyWhileObserved(t *testing.T) {
	now := time.Now()
	release := productionRelease{ProductionReleaseStatus: ProductionReleaseStatus{
		ReleaseID: "wpr-release", State: releaseReady,
	}}
	release.snapshot.Target.Domain = "workers.prod.test"
	if status := release.status(now); status.State != releaseUncertain || status.URL != "" {
		t.Fatalf("unobserved release reported a target: %+v", status)
	}
	release.checkedAt.Valid, release.checkedAt.Time = true, now
	if status := release.status(now); status.State != releaseReady || status.URL != "https://wpr-release.workers.prod.test/invoke" {
		t.Fatalf("ready release did not report its private target: %+v", status)
	}
	if status := release.status(now.Add(time.Minute)); status.State != releaseUncertain || status.URL != "" {
		t.Fatalf("expired observation retained a target: %+v", status)
	}
}

func TestWorkerAppPostgresProductionRelease(t *testing.T) {
	dsn := os.Getenv("WORKER_APP_TEST_DSN")
	if dsn == "" {
		t.Skip("set WORKER_APP_TEST_DSN to an isolated PostgreSQL fixture")
	}
	ctx := t.Context()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("invalid fixture PostgreSQL configuration")
	}
	t.Cleanup(db.Close)
	var identity [8]byte
	if _, err := rand.Read(identity[:]); err != nil {
		t.Fatal(err)
	}
	suffix := hex.EncodeToString(identity[:])
	scope := ProjectScope{OrganizationID: "worker-prod-test-" + suffix, ProjectID: "project"}
	ns := "worker-prod-" + suffix
	profile := platform.WorkerProfileSpec{
		Atespace: ns, WorkerPool: platform.ObjectName{Name: "arm64", Namespace: "ate-test"},
		PoolID: "prod-arm64", Architecture: "arm64", SandboxClass: "gvisor", CPU: "20m", Memory: "64Mi",
		RuntimeImage:           "registry.example.test/runtime@sha256:" + strings.Repeat("1", 64),
		Egress:                 []platform.EgressRule{{Protocol: "tlsPassthrough", Hostname: "registry.example.test", Port: 443}},
		ExecutionRevisionProof: "v1",
	}
	profileSpec, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&profile)
	if err != nil {
		t.Fatal(err)
	}
	target := ProductionTarget{
		Namespace: ns, Domain: "production.example.test", AssignmentID: "approved", Profile: "profile",
		Gateway: platform.GatewayRef{ObjectName: platform.ObjectName{Namespace: ns, Name: "private"}, SectionName: "https"},
		Router:  platform.RouterRef{ObjectName: platform.ObjectName{Namespace: ns, Name: "router"}, Port: 443},
		Pin: platform.ProductionReleasePin{
			Profile:    platform.ObjectPin{UID: "profile-uid", Generation: 1},
			WorkerPool: platform.ObjectPin{UID: "pool-uid", Generation: 1}, GatewayUID: "gateway-uid",
		},
	}
	profileObj := productionTestObject(workerResource.GroupVersion().String(), "WorkerProfile", ns, "profile", target.Pin.Profile.UID, profileSpec)
	poolObj := productionTestObject("ate.dev/v1", "WorkerPool", "ate-test", "arm64", target.Pin.WorkerPool.UID,
		map[string]any{"sandboxClasses": []any{map[string]any{"name": "gvisor"}},
			"template": map[string]any{"nodeSelector": map[string]any{"kubernetes.io/arch": "arm64"}}})
	poolObj.SetLabels(map[string]string{platform.PoolIDLabel: profile.PoolID})
	gatewayObj := productionTestObject(platform.GatewayAPI+"/v1", "Gateway", ns, "private", target.Pin.GatewayUID,
		map[string]any{"listeners": []any{map[string]any{"name": "https", "protocol": "HTTPS", "port": int64(443),
			"allowedRoutes": map[string]any{"namespaces": map[string]any{"from": "Same"}}}}})
	gatewayObj.SetLabels(map[string]string{platform.PrivateProductionGatewayLabel: "true"})
	kube := fake.NewSimpleDynamicClient(runtime.NewScheme(), profileObj, poolObj)
	if err := kube.Tracker().Create(schema.GroupVersionResource{Group: platform.GatewayAPI, Version: "v1", Resource: "gateways"}, gatewayObj, ns); err != nil {
		t.Fatal(err)
	}
	s, err := NewProductionReleaseService(ctx, db, kube, scope, target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, statement := range []string{
			"DELETE FROM worker_app_production_releases WHERE organization_id = $1",
			"DELETE FROM worker_apps WHERE organization_id = $1",
		} {
			if _, err := db.Exec(cleanup, statement, scope.OrganizationID); err != nil {
				t.Error("production PostgreSQL test cleanup failed")
			}
		}
	})
	app := "app-" + strings.Repeat("a", 36)
	promotion := "11111111-1111-4111-8111-111111111111"
	input := ProductionReleaseRequest{
		BuildUUID: "22222222-2222-4222-8222-222222222222", Source: strings.Repeat("3", 64),
		Package:      PackageChoice{Repository: "registry.example.test/app", Digest: "sha256:" + strings.Repeat("4", 64)},
		AssignmentID: target.AssignmentID,
	}
	if _, err := db.Exec(ctx, `INSERT INTO worker_apps (organization_id, project_id, app_id, name, profile, package)
		VALUES ($1, $2, $3, 'app', 'legacy', $4)`, scope.OrganizationID, scope.ProjectID, app, input.Package); err != nil {
		t.Fatal(err)
	}
	selection, err := s.Target(ctx, app)
	if err != nil || selection.OrganizationID != scope.OrganizationID || selection.ProjectID != scope.ProjectID ||
		selection.AppID != app || selection.AssignmentID != target.AssignmentID || !releaseRevision.MatchString(selection.TargetRevision) {
		t.Fatalf("registered app did not return the approved target: %+v, %v", selection, err)
	}
	if _, err := s.Prepare(ctx, app, promotion, input); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("new release admitted without a target revision: %v", err)
	}
	input.TargetRevision = selection.TargetRevision

	var results [2]ProductionReleaseStatus
	var admissionErrors [2]error
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() { results[i], admissionErrors[i] = s.Prepare(ctx, app, promotion, input) })
	}
	wg.Wait()
	if admissionErrors[0] != nil || admissionErrors[1] != nil || results[0] != results[1] ||
		results[0].ReleaseID == "" || results[0].State != releasePreparing || results[0].URL != "" {
		t.Fatalf("identical submissions did not converge: %+v, %v", results, admissionErrors)
	}
	releaseID := results[0].ReleaseID
	changed := input
	changed.Source = strings.Repeat("5", 64)
	if _, err := s.Prepare(ctx, app, promotion, changed); !errors.Is(err, ErrDeploymentChanged) {
		t.Fatalf("changed request reused the production promotion: %v", err)
	}
	if _, err := (&Service{db: db}).Delete(ctx, scope, app, nil); !errors.Is(err, ErrProductionReleaseRetained) {
		t.Fatalf("admitted production release did not protect retirement: %v", err)
	}

	// Simulate the API server storing the HTTPWorker but the worker losing both responses.
	createCalls, hideAfterCreate := 0, false
	kube.PrependReactor("create", "httpworkers", func(action kubetesting.Action) (bool, runtime.Object, error) {
		createCalls++
		obj := action.(kubetesting.CreateAction).GetObject().(*unstructured.Unstructured).DeepCopy()
		obj.SetUID("httpworker-first-uid")
		obj.SetGeneration(1)
		if err := kube.Tracker().Create(workerResource, obj, ns); err != nil {
			return true, nil, err
		}
		hideAfterCreate = true
		return true, nil, apierrors.NewTimeoutError("lost create response", 1)
	})
	kube.PrependReactor("get", "httpworkers", func(kubetesting.Action) (bool, runtime.Object, error) {
		if hideAfterCreate {
			hideAfterCreate = false
			return true, nil, apierrors.NewTimeoutError("lost read response", 1)
		}
		return false, nil, nil
	})
	if processed, err := s.reconcileNext(ctx); !processed || err != nil {
		t.Fatalf("did not reconcile the committed preparation: %v / %v", processed, err)
	}
	unconfirmed, err := s.Get(ctx, app, promotion)
	if err != nil || unconfirmed.State != releaseUncertain || unconfirmed.URL != "" {
		t.Fatalf("create with lost response exposed a route: %+v, %v", unconfirmed, err)
	}
	current, err := kube.Resource(workerResource).Namespace(ns).Get(ctx, releaseID, metav1.GetOptions{})
	if err != nil || current.GetAnnotations()[platform.WorkerAppSubmissionPendingAnnotation] != "true" {
		t.Fatalf("unconfirmed create was eligible for publication: %v", err)
	}
	if _, err := db.Exec(ctx, `UPDATE worker_app_production_releases SET
		next_probe_at = clock_timestamp(), lease_id = gen_random_uuid(),
		lease_until = clock_timestamp() + interval '1 minute' WHERE release_id = $1`, releaseID); err != nil {
		t.Fatal(err)
	}
	s, err = NewProductionReleaseService(ctx, db, kube, scope, target)
	if err != nil {
		t.Fatal(err)
	}
	if processed, err := s.reconcileNext(ctx); processed || err != nil {
		t.Fatalf("restarted reconciler stole a live lease: %v / %v", processed, err)
	}
	if _, err := db.Exec(ctx, `UPDATE worker_app_production_releases SET
		lease_until = clock_timestamp() - interval '1 second' WHERE release_id = $1`, releaseID); err != nil {
		t.Fatal(err)
	}
	if processed, err := s.reconcileNext(ctx); !processed || err != nil {
		t.Fatalf("restarted reconciler did not claim the same release: %v / %v", processed, err)
	}
	current, err = kube.Resource(workerResource).Namespace(ns).Get(ctx, releaseID, metav1.GetOptions{})
	if err != nil || createCalls != 1 || current.GetAnnotations()[platform.WorkerAppSubmissionPendingAnnotation] != "" {
		t.Fatalf("restart did not confirm the existing HTTPWorker: %d, %v", createCalls, err)
	}
	record, err := readProductionRelease(db.QueryRow(ctx, selectProductionRelease, scope.OrganizationID, scope.ProjectID, promotion), false)
	if err != nil || record.workerUID != string(current.GetUID()) || record.executionProfile == nil ||
		record.executionProfile.RuntimeImage != profile.RuntimeImage {
		t.Fatalf("release did not persist the Worker identity and execution recipe: %v", err)
	}
	// The own Worker identity must never be silently rebound to a replacement.
	profileObj.SetGeneration(2)
	if _, err := kube.Resource(workerResource.GroupVersion().WithResource("workerprofiles")).Namespace(ns).
		Update(ctx, profileObj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "UPDATE worker_app_production_releases SET next_probe_at = clock_timestamp() WHERE release_id = $1", releaseID); err != nil {
		t.Fatal(err)
	}
	if processed, err := s.reconcileNext(ctx); !processed || err != nil {
		t.Fatalf("changed pin was not reconciled: %v / %v", processed, err)
	}
	changedPin, err := s.Get(ctx, app, promotion)
	if err != nil || changedPin.State != releaseFailed || changedPin.Reason != "production_profile_changed" || changedPin.URL != "" {
		t.Fatalf("changed pin returned a target: %+v, %v", changedPin, err)
	}

	// The assignment name survives configuration replacement, but its selected resource pins do not.
	updatedTarget := target
	updatedTarget.Pin.Profile.Generation = 2
	updated, err := NewProductionReleaseService(ctx, db, kube, scope, updatedTarget)
	if err != nil {
		t.Fatal(err)
	}
	next, err := updated.Target(ctx, app)
	if err != nil || next.AssignmentID != selection.AssignmentID || next.TargetRevision == selection.TargetRevision {
		t.Fatalf("reconfigured assignment did not change selection: %+v, %v", next, err)
	}
	const nextPromotion = "33333333-3333-4333-8333-333333333333"
	if _, err := updated.Prepare(ctx, app, nextPromotion, input); !errors.Is(err, ErrDeploymentChanged) {
		t.Fatalf("new release selected reconfigured resources: %v", err)
	}
	retry, err := updated.Prepare(ctx, app, promotion, input)
	if err != nil || retry.ReleaseID != releaseID || retry.Reason != "production_target_changed" || retry.URL != "" {
		t.Fatalf("exact retry did not preserve the frozen release: %+v, %v", retry, err)
	}
	fresh := input
	fresh.TargetRevision = next.TargetRevision
	if _, err := updated.Prepare(ctx, app, promotion, fresh); !errors.Is(err, ErrDeploymentChanged) {
		t.Fatalf("retry replaced the old approved target: %v", err)
	}
	if accepted, err := updated.Prepare(ctx, app, nextPromotion, fresh); err != nil || accepted.State != releasePreparing {
		t.Fatalf("new approval for replaced target was rejected: %+v, %v", accepted, err)
	}

	const oldPromotion = "44444444-4444-4444-8444-444444444444"
	oldInput := input
	oldInput.TargetRevision = ""
	oldReleaseID := "wpr-legacy-" + suffix
	if _, err := db.Exec(ctx, `INSERT INTO worker_app_production_releases
		(release_id, organization_id, project_id, app_id, promotion_id, snapshot)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		oldReleaseID, scope.OrganizationID, scope.ProjectID, app, oldPromotion,
		productionSnapshot{Request: oldInput, Target: target}); err != nil {
		t.Fatal(err)
	}
	old, err := updated.Prepare(ctx, app, oldPromotion, oldInput)
	if err != nil || old.ReleaseID != oldReleaseID {
		t.Fatalf("exact legacy retry did not preserve the old release: %+v, %v", old, err)
	}
	if old, err := updated.Get(ctx, app, oldPromotion); err != nil || old.ReleaseID != oldReleaseID {
		t.Fatalf("old release became unreadable: %+v, %v", old, err)
	}
	if _, err := updated.Prepare(ctx, app, oldPromotion, fresh); !errors.Is(err, ErrDeploymentChanged) {
		t.Fatalf("retry acquired a target revision for the old release: %v", err)
	}

	unregistered := "app-" + strings.Repeat("b", 36)
	if _, err := updated.Target(ctx, unregistered); !errors.Is(err, ErrDeploymentNotFound) {
		t.Fatalf("unregistered app retrieved a target: %v", err)
	}
	if _, err := db.Exec(ctx, `UPDATE worker_apps SET deletion_request = 'retiring'
		WHERE organization_id = $1 AND project_id = $2 AND app_id = $3`, scope.OrganizationID, scope.ProjectID, app); err != nil {
		t.Fatal(err)
	}
	if _, err := updated.Target(ctx, app); !errors.Is(err, ErrDeletionPending) {
		t.Fatalf("app being retired retrieved a target: %v", err)
	}
}

func productionTestObject(version, kind, namespace, name, uid string, spec map[string]any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": version, "kind": kind, "spec": spec,
		"metadata": map[string]any{"name": name, "namespace": namespace, "uid": uid, "generation": int64(1)},
	}}
}
