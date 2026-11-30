package workerapps

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/imprun/worker-platform/internal/platform"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var (
	ErrAppInUse                  = errors.New("영향받는 API의 워커 연결을 해제하고 개발 Gateway에 다시 배포하거나 기존 배포를 내리세요")
	ErrProductionReleaseRetained = errors.New("운영 릴리스가 보존된 워커 앱은 삭제할 수 없습니다")
	ErrDeletionPending           = errors.New("앱 삭제를 처리 중입니다. 최신 앱 상태를 확인하세요")
	ErrRetirementUnavailable     = errors.New("API Platform의 삭제 예약을 확인할 수 없습니다. 같은 앱에서 다시 시도하세요")
	actorRevisionSuffix          = regexp.MustCompile(`^[a-f0-9]{18}$`)
)

const appDeletionForUpdate = `SELECT deletion_request, deleted_at IS NOT NULL FROM worker_apps
	WHERE organization_id = $1 AND project_id = $2 AND app_id = $3 FOR UPDATE`

const appRetirementForUpdate = `SELECT deletion_request, deleted_at IS NOT NULL, retirement_actor FROM worker_apps
	WHERE organization_id = $1 AND project_id = $2 AND app_id = $3 FOR UPDATE`

func (s *Service) Delete(ctx context.Context, scope ProjectScope, id string, authorize func(string) error) (bool, error) {
	var requestID string
	var removed bool
	var txOptions pgx.TxOptions
	if s.restricted {
		txOptions.IsoLevel = pgx.ReadCommitted
	}
	err := pgx.BeginTxFunc(ctx, s.db, txOptions, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, appDeletionForUpdate, scope.OrganizationID, scope.ProjectID, id).Scan(&requestID, &removed)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrDeploymentNotFound
		}
		if err != nil || removed || requestID != "" {
			return err
		}
		// The restricted role relies on the owner-installed trigger for this check.
		if !s.restricted {
			var pinned bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM worker_app_production_releases
				WHERE organization_id = $1 AND project_id = $2 AND app_id = $3)`,
				scope.OrganizationID, scope.ProjectID, id).Scan(&pinned); err != nil {
				return err
			}
			if pinned {
				return ErrProductionReleaseRetained
			}
		}

		var request [16]byte
		if _, err := rand.Read(request[:]); err != nil {
			return err
		}
		requestID = hex.EncodeToString(request[:])
		_, err = tx.Exec(ctx, `UPDATE worker_apps SET deletion_request = $4
			WHERE organization_id = $1 AND project_id = $2 AND app_id = $3`,
			scope.OrganizationID, scope.ProjectID, id, requestID)
		return retirementWriteError(err)
	})
	if err != nil || removed {
		return removed, err
	}

	// 권한 서버가 워커의 요청 상태를 조회할 수 있도록 트랜잭션 밖에서 승인받는다.
	if err := authorize(requestID); err != nil {
		if errors.Is(err, ErrAppInUse) {
			// 권한 서버에 저장된 거부 결과만 준비 중인 요청을 되돌릴 수 있다.
			_, resetErr := s.db.Exec(ctx, `UPDATE worker_apps SET deletion_request = ''
				WHERE organization_id = $1 AND project_id = $2 AND app_id = $3 AND deletion_request = $4
					AND deleted_at IS NULL AND retirement_actor IS NULL`,
				scope.OrganizationID, scope.ProjectID, id, requestID)
			if resetErr != nil {
				return false, resetErr
			}
		}
		return false, err
	}

	err = pgx.BeginTxFunc(ctx, s.db, txOptions, func(tx pgx.Tx) error {
		var current string
		var saved []byte
		err := tx.QueryRow(ctx, appRetirementForUpdate, scope.OrganizationID, scope.ProjectID, id).Scan(&current, &removed, &saved)
		if err != nil || removed {
			return err
		}
		if current != requestID {
			return ErrDeletionPending
		}
		target, err := s.target(ctx, scope, id)
		if err != nil {
			return err
		}
		name, owner, err := deploymentIdentity(scope.OrganizationID, scope.ProjectID, id)
		if err != nil {
			return err
		}
		workers := s.kube.Resource(workerResource).Namespace(target.Namespace)
		worker, err := workers.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			worker = nil
		} else if err != nil {
			return err
		} else if worker.GetUID() == "" || worker.GetAnnotations()[appOwnerAnnotation] != owner {
			return ErrDeploymentChanged
		}
		var active platform.OwnedActiveActor
		if len(saved) != 0 {
			if err := json.Unmarshal(saved, &active); err != nil {
				return ErrDeploymentChanged
			}
			if target.RetireActor == nil || active.Atespace != target.RetirementSpace || active.WorkerNamespace != target.Namespace {
				return ErrRetirementUnavailable
			}
			suffix, scoped := strings.CutPrefix(active.Name, "wp-"+name+"-")
			if !scoped || !actorRevisionSuffix.MatchString(suffix) || !releaseUUID.MatchString(active.UID) || active.WorkerUID == "" {
				return ErrDeploymentChanged
			}
			if worker != nil && active.WorkerUID != string(worker.GetUID()) {
				return ErrDeploymentChanged
			}
		}
		if target.RetireActor != nil && worker != nil && worker.GetDeletionTimestamp() == nil {
			candidate, err := activeDevelopmentActor(worker, target.RetirementSpace)
			if err != nil {
				return err
			}
			if candidate != active {
				if candidate == (platform.OwnedActiveActor{}) || candidate.Name == active.Name {
					return ErrDeploymentChanged
				}
				// Persist ownership before deleting the Kubernetes record that supplied it.
				_, err = tx.Exec(ctx, `UPDATE worker_apps SET retirement_actor = $4
					WHERE organization_id = $1 AND project_id = $2 AND app_id = $3`,
					scope.OrganizationID, scope.ProjectID, id, candidate)
				return retirementWriteError(err)
			}
		}
		removed, err = target.removeDevelopment(ctx, s.kube, workers, name, worker)
		if err != nil || !removed {
			return err
		}
		if active != (platform.OwnedActiveActor{}) {
			removed, err = target.RetireActor(ctx, active)
			if err != nil {
				return errors.Join(ErrRetirementUnavailable, err)
			}
			if !removed {
				return nil
			}
		}
		_, err = tx.Exec(ctx, `UPDATE worker_apps SET deleted_at = CURRENT_TIMESTAMP, deletion_request = ''
			WHERE organization_id = $1 AND project_id = $2 AND app_id = $3`,
			scope.OrganizationID, scope.ProjectID, id)
		return retirementWriteError(err)
	})
	return removed && err == nil, err
}

func retirementWriteError(err error) error {
	var pgerr *pgconn.PgError
	if errors.As(err, &pgerr) && pgerr.Code == "23514" && pgerr.ConstraintName == "worker_apps_retained_release" {
		return ErrProductionReleaseRetained
	}
	return err
}

func (target DevelopmentTarget) removeDevelopment(ctx context.Context, client dynamic.Interface,
	workers dynamic.ResourceInterface, name string, worker *unstructured.Unstructured,
) (bool, error) {
	if worker != nil {
		if worker.GetDeletionTimestamp() != nil {
			return false, nil
		}
		uid, resourceVersion := worker.GetUID(), worker.GetResourceVersion()
		foreground := metav1.DeletePropagationForeground
		if err := workers.Delete(ctx, name, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}, PropagationPolicy: &foreground,
		}); err != nil && !apierrors.IsNotFound(err) {
			if apierrors.IsConflict(err) {
				return false, ErrDeploymentChanged
			}
			return false, err
		}
		return false, nil
	}

	// 소유한 HTTPWorker의 종속 HTTPRoute가 없어져야 등록 삭제를 완료한다.
	routes := schema.GroupVersionResource{Group: platform.GatewayAPI, Version: "v1", Resource: "httproutes"}
	_, err := client.Resource(routes).Namespace(target.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

func activeDevelopmentActor(worker *unstructured.Unstructured, space string) (platform.OwnedActiveActor, error) {
	var actor platform.OwnedActiveActor
	job, _, _ := unstructured.NestedBool(worker.Object, "spec", "jobEnabled")
	_, pinned, _ := unstructured.NestedFieldNoCopy(worker.Object, "spec", "productionRelease")
	active, found, err := unstructured.NestedMap(worker.Object, "status", "active")
	if err != nil || job || pinned || !found {
		return actor, err
	}
	actor.Atespace, _ = active["atespace"].(string)
	actor.Name, _ = active["actor"].(string)
	actor.UID, _ = active["actorUID"].(string)
	actor.WorkerUID = string(worker.GetUID())
	actor.WorkerNamespace = worker.GetNamespace()
	revision, _ := active["revision"].(string)
	route, _ := active["route"].(string)
	if actor.Atespace != space {
		return platform.OwnedActiveActor{}, nil
	}
	activeGeneration, _, err := unstructured.NestedInt64(active, "generation")
	if err != nil || activeGeneration > worker.GetGeneration() || activeGeneration < 1 {
		return platform.OwnedActiveActor{}, ErrDeploymentChanged
	}
	if !releaseRevision.MatchString(revision) || !releaseUUID.MatchString(actor.UID) ||
		actor.Name != fmt.Sprintf("wp-%s-%s", worker.GetName(), revision[:18]) ||
		route != worker.GetNamespace()+"/"+worker.GetName() {
		return platform.OwnedActiveActor{}, ErrDeploymentChanged
	}
	return actor, nil
}
