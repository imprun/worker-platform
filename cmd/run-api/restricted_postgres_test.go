package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imprun/worker-platform/internal/platform"
	"github.com/imprun/worker-platform/internal/workerapps"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
)

func TestDatabaseModeKeepsLegacyWorkerAppsAndProductionOnOneDSN(t *testing.T) {
	err := runWithArgs(t.Context(), []string{"-worker-app-dsn-file=separate", "-worker-production-config-file=prod"}, nil)
	if err == nil || !strings.Contains(err.Error(), "legacy mode uses -job-dsn-file") {
		t.Fatalf("legacy mode accepted a separate app database: %v", err)
	}
	err = runWithArgs(t.Context(), []string{"-database-mode=restricted", "-worker-production-config-file=prod"}, nil)
	if err == nil || !strings.Contains(err.Error(), "Production release listener") {
		t.Fatalf("restricted mode accepted a Production release configuration: %v", err)
	}
}

func TestRestrictedRunAPIWithPostgreSQL(t *testing.T) {
	ctx := t.Context()
	db := restrictedTestDatabases(t)
	dir := t.TempDir()
	jobOwnerFile := writeRestrictedTestFile(t, dir, "jobs-owner", db.jobOwner)
	appOwnerFile := writeRestrictedTestFile(t, dir, "apps-owner", db.appOwner)
	jobFile := writeRestrictedTestFile(t, dir, "jobs-runtime", db.jobRuntime)
	appFile := writeRestrictedTestFile(t, dir, "apps-runtime", db.appRuntime)
	tokenFile := writeRestrictedTestFile(t, dir, "job-token", strings.Repeat("x", 32))
	migrate := []string{"-database-mode=migrate", "-job-dsn-file=" + jobOwnerFile, "-worker-app-dsn-file=" + appOwnerFile}
	for range 2 {
		if err := runWithArgs(ctx, migrate, nil); err != nil {
			t.Fatal(err)
		}
	}
	prodDB := restrictedTestPool(t, db.appOwner)
	jobsDB := restrictedTestPool(t, db.jobOwner)
	devDB := restrictedTestPool(t, db.appRuntime)
	grantRestrictedTestJobs(t, jobsDB, db.jobRole)
	grantRestrictedTestApps(t, prodDB, db.appRole)

	const project = "worker-proof"
	const org = "worker-proof-org"
	const devNS = "dev-proof"
	const packageRepo = "registry.example.test/echo"
	const collection = "/projects/" + project + "/worker-apps"
	digest := "sha256:" + strings.Repeat("2", 64)
	var retireCount atomic.Int32
	authority := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fixture-user-token" || r.Header.Get("X-Org-Id") != org {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		authorityPath := "/api/v0.9/projects/" + project
		if r.URL.Path == authorityPath+"/worker-app-access" && (r.Method == http.MethodPost || r.Method == http.MethodGet) {
			_ = json.NewEncoder(w).Encode(workerapps.ProjectScope{OrganizationID: org, ProjectID: project})
			return
		}
		if strings.HasPrefix(r.URL.Path, authorityPath+"/worker-apps/") &&
			strings.HasSuffix(r.URL.Path, "/retirement") && r.Method == http.MethodPut &&
			r.Header.Get("X-Worker-App-Deletion-Request") != "" {
			retireCount.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer authority.Close()
	transport := http.DefaultTransport
	http.DefaultTransport = authority.Client().Transport
	defer func() { http.DefaultTransport = transport }()

	devProfile := platform.WorkerProfileSpec{
		Atespace: devNS, WorkerPool: platform.ObjectName{Name: "arm", Namespace: "ate"},
		PoolID: "arm", Architecture: "arm64", SandboxClass: "gvisor", CPU: "20m", Memory: "64Mi",
		RuntimeImage: "registry.example.test/runtime@sha256:" + strings.Repeat("1", 64),
		Egress:       []platform.EgressRule{{Protocol: "tlsPassthrough", Hostname: "registry.example.test", Port: 443}},
	}
	spec, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&devProfile)
	if err != nil {
		t.Fatal(err)
	}
	kube := fake.NewSimpleDynamicClient(runtime.NewScheme(), &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "workerplatform.imprun.dev/v1alpha3", "kind": "WorkerProfile",
		"metadata": map[string]any{"name": "arm", "namespace": devNS}, "spec": spec,
	}})
	router := platform.RouterRef{ObjectName: platform.ObjectName{Name: "router", Namespace: "ate"}, Port: 443}
	dev := workerAppConfig{
		PlatformURL: authority.URL, Domain: "workers.dev.test", EchoPackage: packageRepo + "@" + digest,
		Gateway: platform.GatewayRef{ObjectName: platform.ObjectName{Name: "dev", Namespace: devNS}, SectionName: "https"},
		Router:  router, Projects: []workerAppProject{{OrganizationID: org, ProjectID: project, ApprovedProfiles: []string{"arm"}}},
	}
	encoded, err := json.Marshal(dev)
	if err != nil {
		t.Fatal(err)
	}
	configFile := writeRestrictedTestFile(t, dir, "app-config", string(encoded))
	runArgs := func(address, jobs, apps string) []string {
		return []string{
			"-database-mode=restricted", "-namespace=" + devNS, "-job-listen=" + address,
			"-worker-app-config-file=" + configFile, "-job-dsn-file=" + jobs,
			"-job-token-file=" + tokenFile, "-worker-app-dsn-file=" + apps,
		}
	}
	newKubeClient := func() (dynamic.Interface, error) { return kube, nil }
	assertRejected := func(t *testing.T, jobFile, appFile, want string) {
		t.Helper()
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		err := runWithArgs(probe, runArgs("127.0.0.1:0", jobFile, appFile), newKubeClient)
		if err == nil || want != "" && !strings.Contains(err.Error(), want) {
			t.Fatalf("expected startup to reject the database identity or grant, got %v", err)
		}
	}
	t.Run("rejects owners and swapped runtime identities", func(t *testing.T) {
		assertRejected(t, jobOwnerFile, appFile, "")
		assertRejected(t, jobFile, appOwnerFile, "")
		wrongJob := writeRestrictedTestFile(t, dir, "apps-role-on-jobs", db.appRoleOnJobs)
		wrongApp := writeRestrictedTestFile(t, dir, "jobs-role-on-apps", db.jobRoleOnApps)
		assertRejected(t, wrongJob, appFile, "")
		assertRejected(t, jobFile, wrongApp, "")
		grantRestrictedTestApps(t, prodDB, db.jobRole)
		t.Cleanup(func() {
			restrictedTestSQL(t, prodDB, "REVOKE SELECT ON worker_apps, worker_pool_assignments FROM "+db.jobRole)
			restrictedTestSQL(t, prodDB, "REVOKE INSERT (organization_id,project_id,app_id,name,profile,package), "+
				"UPDATE (deletion_request,deleted_at) ON worker_apps FROM "+db.jobRole)
			restrictedTestSQL(t, prodDB, "REVOKE INSERT (organization_id,project_id,worker_pool_id,assignment_id,profile,profile_uid,profile_generation) ON worker_pool_assignments FROM "+db.jobRole)
		})
		assertRejected(t, jobFile, wrongApp, "require distinct logins")
	})
	t.Run("rejects Jobs connection to the shared Production database", func(t *testing.T) {
		// The shared database can have a complete Job schema and exact Job grants.
		// Its co-located Worker App/Production relations must still prevent startup.
		if err := runWithArgs(ctx, []string{"-database-mode=migrate", "-job-dsn-file=" + appOwnerFile}, nil); err != nil {
			t.Fatal(err)
		}
		grantRestrictedTestJobs(t, prodDB, db.jobRole)
		shared := writeRestrictedTestFile(t, dir, "jobs-role-on-shared-db", db.jobRoleOnApps)
		assertRejected(t, shared, appFile, "must use a database separate")
	})
	for _, tc := range []struct {
		name, ordered, reason string
		owner                 *pgxpool.Pool
		role                  string
	}{
		{"missing Job insert", "INSERT (input) ON wp_job_runs", "lacks required API write privileges", jobsDB, db.jobRole},
		{"missing Job publication lock privilege", "UPDATE (epoch) ON wp_job_publications", "lacks required API write privileges", jobsDB, db.jobRole},
		{"missing App insert", "INSERT (name) ON worker_apps", "missing required PostgreSQL column writes", prodDB, db.appRole},
		{"missing App update", "UPDATE (deleted_at) ON worker_apps", "missing required PostgreSQL column writes", prodDB, db.appRole},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restrictedTestSQL(t, tc.owner, "REVOKE "+tc.ordered+" FROM "+tc.role)
			t.Cleanup(func() { restrictedTestSQL(t, tc.owner, "GRANT "+tc.ordered+" TO "+tc.role) })
			assertRejected(t, jobFile, appFile, tc.reason)
		})
	}
	t.Run("rejects a table-level App write", func(t *testing.T) {
		restrictedTestSQL(t, prodDB, "GRANT UPDATE ON worker_apps TO "+db.appRole)
		t.Cleanup(func() {
			restrictedTestSQL(t, prodDB, "REVOKE UPDATE ON worker_apps FROM "+db.appRole)
			restrictedTestSQL(t, prodDB, "GRANT UPDATE (deletion_request, deleted_at) ON worker_apps TO "+db.appRole)
		})
		assertRejected(t, jobFile, appFile, "protected or excessive PostgreSQL privileges")
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	_ = listener.Close()
	serverCtx, cancel := context.WithCancel(ctx)
	serverExit := make(chan error, 1)
	go func() { serverExit <- runWithArgs(serverCtx, runArgs(address, jobFile, appFile), newKubeClient) }()
	serverStopped := false
	defer func() {
		cancel()
		if serverStopped {
			return
		}
		select {
		case <-serverExit:
		case <-time.After(7 * time.Second):
			t.Error("Run API did not stop")
		}
	}()
	client := &http.Client{Timeout: time.Second, Transport: &http.Transport{}}
	base := "http://" + address
	for deadline := time.Now().Add(10 * time.Second); ; {
		select {
		case err := <-serverExit:
			serverStopped = true
			t.Fatalf("restricted Run API exited before readiness: %v", err)
		default:
		}
		response, err := client.Get(base + "/readyz")
		if response != nil {
			_ = response.Body.Close()
		}
		if err == nil && response.StatusCode == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("restricted Run API never became Ready")
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Log("restricted Job and Worker Apps accounts started the Run API, /readyz returned 200")

	call := func(method, path, organization, body string, want int) []byte {
		t.Helper()
		request, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer fixture-user-token")
		request.Header.Set("X-Org-Id", organization)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		result, err := io.ReadAll(response.Body)
		if err != nil || response.StatusCode != want {
			t.Fatalf("%s %s: want %d, got %d, %s (%v)", method, path, want, response.StatusCode, result, err)
		}
		return result
	}
	register := func(name string) string {
		t.Helper()
		body := fmt.Sprintf("{%q:%q,%q:%q,%q:{%q:%q}}", "name", name, "profile", "arm", "package", "sample", "echo")
		result := call(http.MethodPost, collection, org, body, http.StatusCreated)
		var app workerapps.App
		if err := json.Unmarshal(result, &app); err != nil || app.ID == "" {
			t.Fatalf("registration response missing app ID: %v", err)
		}
		return app.ID
	}
	app := register("retained")
	if again := register("retained"); again != app {
		t.Fatal("repeated registration returned a different app")
	}
	prod := platform.ObjectName{Namespace: "prod-proof", Name: "prod"}
	production, err := workerapps.NewProductionReleaseService(ctx, prodDB, kube,
		workerapps.ProjectScope{OrganizationID: org, ProjectID: project}, workerapps.ProductionTarget{
			Namespace: prod.Namespace, Domain: "workers.prod.test", AssignmentID: "approved", Profile: "arm",
			Gateway: platform.GatewayRef{ObjectName: prod, SectionName: "https"}, Router: router,
			Pin: platform.ProductionReleasePin{Profile: platform.ObjectPin{UID: "profile", Generation: 1},
				WorkerPool: platform.ObjectPin{UID: "pool", Generation: 1}, GatewayUID: "gateway"},
		})
	if err != nil {
		t.Fatal(err)
	}
	target, err := production.Target(ctx, app)
	if err != nil || target.AppID != app || target.OrganizationID != org {
		t.Fatalf("Production did not see the registered app: %+v (%v)", target, err)
	}
	request := workerapps.ProductionReleaseRequest{
		BuildUUID: "22222222-2222-4222-8222-222222222222", Source: strings.Repeat("3", 64),
		Package:      workerapps.PackageChoice{Repository: packageRepo, Digest: digest},
		AssignmentID: target.AssignmentID, TargetRevision: target.TargetRevision,
	}
	const promotion = "11111111-1111-4111-8111-111111111111"
	first, err := production.Prepare(ctx, app, promotion, request)
	if err != nil || first.ReleaseID == "" {
		t.Fatalf("Production prepare failed: %v", err)
	}
	if again, err := production.Prepare(ctx, app, promotion, request); err != nil || again.ReleaseID != first.ReleaseID {
		t.Fatalf("Production retry changed the release: %v", err)
	}
	call(http.MethodDelete, collection+"/"+app, "other-org", "", http.StatusForbidden)
	call(http.MethodDelete, "/projects/other-project/worker-apps/"+app, org, "", http.StatusForbidden)
	body := call(http.MethodDelete, collection+"/"+app, org, "", http.StatusConflict)
	if !strings.Contains(string(body), workerapps.ErrProductionReleaseRetained.Error()) || retireCount.Load() != 0 {
		t.Fatalf("retained release was not blocked before Platform retirement: %s", body)
	}
	unpinned := register("unpinned")
	call(http.MethodDelete, collection+"/"+unpinned, org, "", http.StatusNoContent)
	if retireCount.Load() != 1 {
		t.Fatal("unpublished retirement did not use the Platform authorization contract")
	}
	if _, err := production.Target(ctx, unpinned); !errors.Is(err, workerapps.ErrDeploymentNotFound) {
		t.Fatalf("retired app remains selectable for Production: %v", err)
	}
	for _, statement := range []string{
		"SELECT snapshot FROM worker_app_production_releases",
		"UPDATE worker_app_production_releases SET state='failed'",
		"DELETE FROM worker_app_production_releases",
		"ALTER TABLE worker_app_production_releases ADD COLUMN leaked text",
		"CREATE TABLE public.unauthorized_ddl (id int)",
	} {
		_, err := devDB.Exec(ctx, statement)
		if code := sqlState(err); code != "42501" {
			t.Errorf("expected insufficient privilege for %s, got %s (%v)", statement, code, err)
		}
	}
	for _, statement := range []string{
		"UPDATE worker_apps SET deletion_request = 'direct-reservation' WHERE app_id = $1",
		"UPDATE worker_apps SET deleted_at = now() WHERE app_id = $1",
	} {
		if _, err := devDB.Exec(ctx, statement, app); err == nil {
			t.Errorf("retained app retirement was possible through SQL: %s", statement)
		}
	}
	t.Log("authorized registration, Production lookup and idempotent prepare, protected retirement, and direct privilege denials passed")
}

func sqlState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

type restrictedDatabaseFixture struct {
	jobOwner, appOwner           string
	jobRole, appRole             string
	jobRuntime, appRuntime       string
	jobRoleOnApps, appRoleOnJobs string
}

func restrictedTestDatabases(t *testing.T) restrictedDatabaseFixture {
	t.Helper()
	dsnFile, dataDir := os.Getenv("WORKER_RESTRICTED_TEST_ADMIN_DSN_FILE"), os.Getenv("WORKER_RESTRICTED_TEST_DATA_DIR")
	if dsnFile == "" || dataDir == "" {
		if os.Getenv("WORKER_RESTRICTED_TEST_REQUIRED") == "1" {
			t.Fatal("required PostgreSQL test needs WORKER_RESTRICTED_TEST_ADMIN_DSN_FILE and WORKER_RESTRICTED_TEST_DATA_DIR")
		}
		t.Skip("requires explicit disposable local PostgreSQL DSN and data directory")
	}
	data, err := os.ReadFile(dsnFile)
	if err != nil {
		t.Fatal(err)
	}
	config, err := pgxpool.ParseConfig(strings.TrimSpace(string(data)))
	if err != nil || config.ConnConfig.Host != "127.0.0.1" || config.ConnConfig.Database != "postgres" {
		t.Fatal("fixture requires an explicit 127.0.0.1 PostgreSQL connection")
	}
	admin := restrictedTestPool(t, strings.TrimSpace(string(data)))
	var actualDir, address string
	err = admin.QueryRow(t.Context(), "SELECT current_setting('data_directory'), host(inet_server_addr())").Scan(&actualDir, &address)
	if err != nil || address != "127.0.0.1" || filepath.Clean(actualDir) != filepath.Clean(dataDir) {
		t.Fatalf("could not verify disposable PostgreSQL instance: %v", err)
	}
	var identifier [10]byte
	rand.Read(identifier[:])
	prefix := "wp_test_" + hex.EncodeToString(identifier[:])
	jobRole, appRole, jobs, apps := prefix+"_job", prefix+"_app", prefix+"_jobs", prefix+"_apps"
	jobPassword, appPassword := rand.Text(), rand.Text()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, statement := range []string{"DROP DATABASE IF EXISTS " + jobs + " WITH (FORCE)",
			"DROP DATABASE IF EXISTS " + apps + " WITH (FORCE)", "DROP ROLE IF EXISTS " + jobRole, "DROP ROLE IF EXISTS " + appRole} {
			if _, err := admin.Exec(ctx, statement); err != nil {
				t.Errorf("cleanup failed: %v", err)
			}
		}
	})
	for name, password := range map[string]string{jobRole: jobPassword, appRole: appPassword} {
		if _, err := admin.Exec(t.Context(), "CREATE ROLE "+name+" LOGIN PASSWORD '"+password+"'"); err != nil {
			t.Fatal("could not create disposable runtime role")
		}
	}
	restrictedTestSQL(t, admin, "CREATE DATABASE "+jobs)
	restrictedTestSQL(t, admin, "CREATE DATABASE "+apps)
	conn := config.ConnConfig
	host := net.JoinHostPort(conn.Host, fmt.Sprint(conn.Port))
	ownerIdentity := url.User(conn.User)
	if conn.Password != "" {
		ownerIdentity = url.UserPassword(conn.User, conn.Password)
	}
	owner := func(db string) string {
		return (&url.URL{Scheme: "postgres", User: ownerIdentity, Host: host, Path: db, RawQuery: "sslmode=disable"}).String()
	}
	dev := func(db, role, password string) string {
		return (&url.URL{Scheme: "postgres", User: url.UserPassword(role, password), Host: host, Path: db, RawQuery: "sslmode=disable"}).String()
	}
	return restrictedDatabaseFixture{
		jobOwner: owner(jobs), appOwner: owner(apps), jobRole: jobRole, appRole: appRole,
		jobRuntime: dev(jobs, jobRole, jobPassword), appRuntime: dev(apps, appRole, appPassword),
		jobRoleOnApps: dev(apps, jobRole, jobPassword), appRoleOnJobs: dev(jobs, appRole, appPassword),
	}
}

func grantRestrictedTestJobs(t *testing.T, db *pgxpool.Pool, role string) {
	t.Helper()
	for _, grant := range []string{
		"USAGE ON SCHEMA public", "SELECT ON ALL TABLES IN SCHEMA public",
		"INSERT (namespace, worker, worker_uid, revision, idempotency_key, input, deadline_at, site_session_id) ON wp_job_runs",
		"UPDATE (epoch) ON wp_job_publications",
	} {
		restrictedTestSQL(t, db, "GRANT "+grant+" TO "+role)
	}
}

func grantRestrictedTestApps(t *testing.T, db *pgxpool.Pool, role string) {
	t.Helper()
	for _, grant := range []string{
		"USAGE ON SCHEMA public", "SELECT ON worker_apps, worker_pool_assignments",
		"INSERT (organization_id, project_id, app_id, name, profile, package), UPDATE (deletion_request, deleted_at) ON worker_apps",
		"INSERT (organization_id, project_id, worker_pool_id, assignment_id, profile, profile_uid, profile_generation) ON worker_pool_assignments",
	} {
		restrictedTestSQL(t, db, "GRANT "+grant+" TO "+role)
	}
}
func restrictedTestPool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal("could not open disposable PostgreSQL pool")
	}
	t.Cleanup(pool.Close)
	return pool
}

func restrictedTestSQL(t *testing.T, db *pgxpool.Pool, statement string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 5*time.Second)
	defer cancel()
	if _, err := db.Exec(ctx, statement); err != nil {
		t.Fatalf("fixture statement failed: %v", err)
	}
}

func writeRestrictedTestFile(t *testing.T, directory, name, value string) string {
	t.Helper()
	path := filepath.Join(directory, name)
	if err := os.WriteFile(path, []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
