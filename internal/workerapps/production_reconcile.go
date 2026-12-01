package workerapps

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/imprun/worker-platform/internal/apppackage"
	"github.com/imprun/worker-platform/internal/platform"
	"github.com/jackc/pgx/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

const reconcileProductionInterval = 2 * time.Second

type productionObservation struct {
	state, reason, revision string
}

// Run reconciles committed preparation intents even if their requesters disconnected.
func (s *ProductionReleaseService) Run(ctx context.Context) {
	ticker := time.NewTicker(reconcileProductionInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		attempt, cancel := context.WithTimeout(ctx, 12*time.Second)
		worked, err := s.reconcileNext(attempt)
		cancel()
		if err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "production release reconciliation interrupted")
		}
		if err == nil && worked {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *ProductionReleaseService) reconcileNext(ctx context.Context) (bool, error) {
	release, err := readProductionRelease(s.db.QueryRow(ctx, `UPDATE worker_app_production_releases
		SET lease_id = gen_random_uuid(), lease_until = clock_timestamp() + interval '20 seconds'
		WHERE release_id = (SELECT release_id FROM worker_app_production_releases
			WHERE organization_id = $1 AND project_id = $2 AND state <> 'failed'
				AND next_probe_at <= clock_timestamp() AND (lease_until IS NULL OR lease_until < clock_timestamp())
			ORDER BY next_probe_at, release_id FOR UPDATE SKIP LOCKED LIMIT 1)
		RETURNING `+productionReleaseColumns+`, lease_id::text`, s.scope.OrganizationID, s.scope.ProjectID), true)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	observed := s.observeProduction(ctx, release)
	_, err = s.db.Exec(ctx, `UPDATE worker_app_production_releases
		SET state = $3, reason = $4, execution_revision = COALESCE(NULLIF($5, ''), execution_revision), checked_at = clock_timestamp(),
			next_probe_at = clock_timestamp() + interval '5 seconds', lease_id = NULL, lease_until = NULL
		WHERE release_id = $1 AND lease_id = $2::uuid AND lease_until > clock_timestamp()`,
		release.ReleaseID, release.leaseID, observed.state, observed.reason, observed.revision)
	return true, err
}

func (s *ProductionReleaseService) observeProduction(ctx context.Context, release productionRelease) productionObservation {
	if release.snapshot.Target != s.target {
		return productionObservation{state: releaseFailed, reason: "production_target_changed"}
	}
	target := release.snapshot.Target
	profiles := s.kube.Resource(workerResource.GroupVersion().WithResource("workerprofiles")).Namespace(target.Namespace)
	obj, err := profiles.Get(ctx, target.Profile, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return productionObservation{state: releaseFailed, reason: "production_profile_missing"}
	}
	if err != nil {
		return productionObservation{state: releaseUncertain, reason: "production_profile_unavailable"}
	}
	if obj.GetDeletionTimestamp() != nil || !target.Pin.Profile.Matches(string(obj.GetUID()), obj.GetGeneration()) {
		return productionObservation{state: releaseFailed, reason: "production_profile_changed"}
	}
	profile := platform.WorkerProfile{
		APIVersion: platform.WorkerVersion, Kind: "WorkerProfile",
		Metadata: platform.ObjectName{Namespace: target.Namespace, Name: target.Profile},
	}
	spec, _, err := unstructured.NestedMap(obj.Object, "spec")
	if err != nil || runtime.DefaultUnstructuredConverter.FromUnstructured(spec, &profile.Spec) != nil {
		return productionObservation{state: releaseFailed, reason: "invalid_production_profile"}
	}
	profile.Spec.WorkerPoolPin = &target.Pin.WorkerPool
	cluster := platform.KubernetesClient{Client: s.kube}
	if err := cluster.CheckPrivateProductionGateway(ctx, target.Gateway, target.Pin.GatewayUID); err != nil {
		if errors.Is(err, platform.ErrProductionPinChanged) {
			return productionObservation{state: releaseFailed, reason: "private_production_gateway_changed"}
		}
		return productionObservation{state: releaseUncertain, reason: "private_production_gateway_unverified"}
	}
	if err := cluster.CheckWorkerPool(ctx, profile); err != nil {
		if errors.Is(err, platform.ErrProductionPinChanged) {
			return productionObservation{state: releaseFailed, reason: "production_pool_changed"}
		}
		return productionObservation{state: releaseUncertain, reason: "production_pool_unverified"}
	}

	pkg := release.snapshot.Request.Package
	worker := target.worker(release.ReleaseID, pkg.Repository+"@"+pkg.Digest)
	if _, err := platform.BuildATEPlan(worker, profile); err != nil {
		return productionObservation{state: releaseFailed, reason: "invalid_production_recipe"}
	}
	unpinned := profile.Spec
	unpinned.WorkerPoolPin = nil
	if release.executionProfile == nil {
		tag, err := s.db.Exec(ctx, `UPDATE worker_app_production_releases SET execution_profile = $3
			WHERE release_id = $1 AND lease_id = $2::uuid AND lease_until > clock_timestamp()
				AND execution_profile IS NULL`, release.ReleaseID, release.leaseID, unpinned)
		if err != nil || tag.RowsAffected() != 1 {
			return productionObservation{state: releaseUncertain, reason: "production_profile_not_committed"}
		}
	} else if !reflect.DeepEqual(*release.executionProfile, unpinned) {
		return productionObservation{state: releaseFailed, reason: "production_profile_snapshot_changed"}
	}
	current, err := s.ensureProductionWorker(ctx, release, worker)
	if errors.Is(err, ErrDeploymentChanged) {
		return productionObservation{state: releaseFailed, reason: "production_worker_identity_changed"}
	}
	if err != nil {
		return productionObservation{state: releaseUncertain, reason: "production_worker_unverified"}
	}
	return s.observeProductionRoute(ctx, release, worker, profile, current)
}

func (s *ProductionReleaseService) ensureProductionWorker(ctx context.Context, release productionRelease,
	worker platform.Worker,
) (*unstructured.Unstructured, error) {
	spec, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&worker.Spec)
	if err != nil {
		return nil, err
	}
	inputs, err := json.Marshal(release.snapshot)
	if err != nil {
		return nil, err
	}
	fingerprint := sha256.Sum256(append([]byte(release.ReleaseID+"/"), inputs...))
	owner := fmt.Sprintf("%x", fingerprint)
	workers := s.kube.Resource(workerResource).Namespace(worker.Metadata.Namespace)
	current, err := workers.Get(ctx, release.ReleaseID, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if release.workerUID != "" {
			return nil, ErrDeploymentChanged
		}
		desired := &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": workerResource.GroupVersion().String(), "kind": worker.Kind, "spec": spec,
		}}
		desired.SetNamespace(worker.Metadata.Namespace)
		desired.SetName(release.ReleaseID)
		desired.SetAnnotations(map[string]string{
			appOwnerAnnotation: owner, platform.WorkerAppSubmissionPendingAnnotation: "true",
		})
		current, err = workers.Create(ctx, desired, metav1.CreateOptions{})
		if err != nil {
			// The API server may have committed a create even when its response was lost.
			current, err = workers.Get(ctx, release.ReleaseID, metav1.GetOptions{})
		}
	}
	if err != nil {
		return nil, err
	}
	observed, _, err := unstructured.NestedMap(current.Object, "spec")
	if err != nil {
		return nil, err
	}
	pending := current.GetAnnotations()[platform.WorkerAppSubmissionPendingAnnotation] == "true"
	uid := string(current.GetUID())
	if current.GetName() != release.ReleaseID || current.GetNamespace() != worker.Metadata.Namespace ||
		uid == "" || !ownsDeployment(current, owner) || !reflect.DeepEqual(observed, spec) ||
		release.workerUID != "" && release.workerUID != uid || release.workerUID == "" && !pending {
		return nil, ErrDeploymentChanged
	}
	if release.workerUID == "" {
		tag, err := s.db.Exec(ctx, `UPDATE worker_app_production_releases SET worker_uid = $3
			WHERE release_id = $1 AND lease_id = $2::uuid AND lease_until > clock_timestamp()
				AND (worker_uid = '' OR worker_uid = $3)`, release.ReleaseID, release.leaseID, uid)
		if err != nil || tag.RowsAffected() != 1 {
			return nil, errors.Join(err, errors.New("worker release claim no longer owns publication"))
		}
	}
	if pending {
		// Provide the confirmed UID to the controller only after committing it to PostgreSQL.
		annotations := current.GetAnnotations()
		delete(annotations, platform.WorkerAppSubmissionPendingAnnotation)
		current.SetAnnotations(annotations)
		return workers.Update(ctx, current, metav1.UpdateOptions{})
	}
	return current, nil
}

func (s *ProductionReleaseService) observeProductionRoute(ctx context.Context, release productionRelease, worker platform.Worker,
	profile platform.WorkerProfile, current *unstructured.Unstructured,
) productionObservation {
	type activeRevision struct {
		Generation int64              `json:"generation"`
		Profile    platform.ObjectPin `json:"profile"`
		AppPackage string             `json:"appPackage"`
		Revision   string             `json:"revision"`
		Actor      string             `json:"actor"`
		Atespace   string             `json:"atespace"`
		ActorUID   string             `json:"actorUID"`
	}
	var status struct {
		Generation int64              `json:"observedGeneration"`
		Active     *activeRevision    `json:"active"`
		Conditions []metav1.Condition `json:"conditions"`
	}
	raw, _, err := unstructured.NestedMap(current.Object, "status")
	if err != nil || runtime.DefaultUnstructuredConverter.FromUnstructured(raw, &status) != nil {
		return productionObservation{state: releaseUncertain, reason: "production_status_unverified"}
	}
	condition := meta.FindStatusCondition(status.Conditions, "Ready")
	generation := current.GetGeneration()
	if condition == nil || status.Generation != generation || condition.ObservedGeneration != generation ||
		condition.Status != metav1.ConditionTrue {
		if condition != nil && condition.ObservedGeneration == generation {
			switch condition.Reason {
			case "InvalidWorker", "InvalidProfile", "ProfileMissing", "ProductionProfileChanged", "ProductionRevisionRejected":
				return productionObservation{state: releaseFailed, reason: "production_configuration_rejected"}
			case "RouteRecoveryUnconfirmed":
				return productionObservation{state: releaseUncertain, reason: "production_route_unverified"}
			}
		}
		if release.State == releaseReady {
			return productionObservation{state: releaseUncertain, reason: "production_readiness_lost"}
		}
		if time.Since(release.createdAt) > 3*time.Minute {
			return productionObservation{state: releaseUncertain, reason: "production_readiness_unconfirmed"}
		}
		return productionObservation{state: releasePreparing, reason: "waiting_for_production_worker"}
	}
	active := status.Active
	if active == nil || active.Generation != generation || active.Profile != release.snapshot.Target.Pin.Profile ||
		active.AppPackage != worker.Spec.AppPackage || active.ActorUID == "" || !releaseRevision.MatchString(active.Revision) {
		return productionObservation{state: releaseUncertain, reason: "production_execution_identity_unverified"}
	}
	if release.ExecutionRevision != "" && release.ExecutionRevision != active.Revision {
		return productionObservation{state: releaseFailed, reason: "production_execution_revision_changed"}
	}
	owner := metav1.NewControllerRef(current, workerResource.GroupVersion().WithKind("HTTPWorker"))
	owner.BlockOwnerDeletion = nil
	cluster := platform.KubernetesClient{Client: s.kube}
	ready, err := cluster.ProductionRouteReady(ctx, worker, profile, *owner, active.Revision, active.Actor, active.Atespace)
	if err != nil || !ready {
		return productionObservation{state: releaseUncertain, reason: "production_route_unverified"}
	}
	if !s.probeProductionRoute(ctx, release.endpoint(), active.Revision, release.snapshot.Request.Package.Digest) {
		return productionObservation{state: releaseUncertain, reason: "production_route_probe_failed"}
	}
	return productionObservation{state: releaseReady, revision: active.Revision}
}

func (s *ProductionReleaseService) probeProductionRoute(ctx context.Context, endpoint, revision, digest string) bool {
	// Invalid JSON is rejected by the trusted runtime before launching the worker app.
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader("{"))
	if err != nil {
		return false
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := s.probe.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	revisions := response.Header.Values(apppackage.ExecutionRevisionHeader)
	digests := response.Header.Values("X-Imprun-Worker-Package-Digest")
	return response.StatusCode == http.StatusBadRequest && len(revisions) == 1 && revisions[0] == revision &&
		len(digests) == 1 && digests[0] == digest
}
