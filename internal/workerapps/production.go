package workerapps

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/imprun/worker-platform/internal/apppackage"
	"github.com/imprun/worker-platform/internal/platform"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/client-go/dynamic"
)

var (
	releaseUUID     = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	releaseRevision = regexp.MustCompile(`^[a-f0-9]{64}$`)
	releaseAppID    = regexp.MustCompile(`^app-[a-f0-9]{36}$`)
)

const (
	releasePreparing = "preparing"
	releaseReady     = "ready"
	releaseFailed    = "failed"
	releaseUncertain = "uncertain"
)

// ProductionTarget is supplied by the operator. Request bodies cannot choose the route or pool.
type ProductionTarget struct {
	Namespace    string                        `json:"namespace"`
	Domain       string                        `json:"domain"`
	AssignmentID string                        `json:"workerPoolAssignmentId"`
	Profile      string                        `json:"profile"`
	Pin          platform.ProductionReleasePin `json:"pin"`
	Gateway      platform.GatewayRef           `json:"gateway"`
	Router       platform.RouterRef            `json:"router"`
}

type ProductionReleaseRequest struct {
	BuildUUID      string        `json:"buildUuid"`
	Source         string        `json:"sourceRevision"`
	Package        PackageChoice `json:"package"`
	AssignmentID   string        `json:"workerPoolAssignmentId"`
	TargetRevision string        `json:"targetRevision,omitempty"`
}

// ProductionReleaseTarget identifies the approved target without exposing its configuration.
type ProductionReleaseTarget struct {
	OrganizationID string `json:"organizationId"`
	ProjectID      string `json:"projectId"`
	AppID          string `json:"appId"`
	AssignmentID   string `json:"workerPoolAssignmentId"`
	TargetRevision string `json:"targetRevision"`
}

type ProductionReleaseStatus struct {
	ReleaseID         string `json:"releaseId"`
	PromotionID       string `json:"promotionId"`
	State             string `json:"state"`
	Reason            string `json:"reason,omitempty"`
	ExecutionRevision string `json:"executionRevision,omitempty"`
	URL               string `json:"url,omitempty"`
}

type productionSnapshot struct {
	Request ProductionReleaseRequest `json:"request"`
	Target  ProductionTarget         `json:"target"`
}

type productionRelease struct {
	ProductionReleaseStatus
	snapshot         productionSnapshot
	executionProfile *platform.WorkerProfileSpec
	appID            string
	workerUID        string
	leaseID          string
	createdAt        time.Time
	checkedAt        sql.NullTime
}

type ProductionReleaseService struct {
	db             *pgxpool.Pool
	kube           dynamic.Interface
	scope          ProjectScope
	target         ProductionTarget
	targetRevision string
	probe          *http.Client
}

func NewProductionReleaseService(ctx context.Context, db *pgxpool.Pool, kube dynamic.Interface,
	scope ProjectScope, target ProductionTarget,
) (*ProductionReleaseService, error) {
	if db == nil || kube == nil || scope.OrganizationID == "" || !projectHandle.MatchString(scope.ProjectID) ||
		!projectHandle.MatchString(target.AssignmentID) {
		return nil, errors.New("production releases require an approved project and assignment")
	}
	examplePackage := "packages.example.invalid/worker/app@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	if err := target.worker("wpr-config", examplePackage).Validate(); err != nil {
		return nil, fmt.Errorf("production target: %w", err)
	}
	revision, err := target.revision()
	if err != nil {
		return nil, fmt.Errorf("hash production target: %w", err)
	}
	if err := initializeAppSchema(ctx, db); err != nil {
		return nil, err
	}
	return &ProductionReleaseService{
		db: db, kube: kube, scope: scope, target: target, targetRevision: revision,
		probe: &http.Client{
			Timeout:       5 * time.Second,
			Transport:     &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (t ProductionTarget) revision() (string, error) {
	canonical, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(canonical)), nil
}

func (s *ProductionReleaseService) Target(ctx context.Context, appID string) (ProductionReleaseTarget, error) {
	if !releaseAppID.MatchString(appID) {
		return ProductionReleaseTarget{}, ErrInvalidInput
	}
	app, err := scanApp(s.db.QueryRow(ctx, appByID, s.scope.OrganizationID, s.scope.ProjectID, appID))
	if errors.Is(err, pgx.ErrNoRows) {
		return ProductionReleaseTarget{}, ErrDeploymentNotFound
	}
	if err != nil {
		return ProductionReleaseTarget{}, err
	}
	if app.DeletionRequested {
		return ProductionReleaseTarget{}, ErrDeletionPending
	}
	return ProductionReleaseTarget{
		OrganizationID: s.scope.OrganizationID, ProjectID: s.scope.ProjectID, AppID: appID,
		AssignmentID: s.target.AssignmentID, TargetRevision: s.targetRevision,
	}, nil
}

func (t ProductionTarget) worker(name, pkg string) platform.Worker {
	return platform.Worker{
		APIVersion: platform.WorkerVersion, Kind: "HTTPWorker",
		Metadata: platform.ObjectName{Namespace: t.Namespace, Name: name},
		Spec: platform.WorkerSpec{
			Profile: t.Profile, AppPackage: pkg, ProductionRelease: &t.Pin,
			Trigger: platform.HTTPTrigger{Hostname: name + "." + t.Domain, Path: "/invoke", Gateway: t.Gateway, Router: t.Router},
		},
	}
}

func (r productionRelease) endpoint() string {
	return (&url.URL{Scheme: "https", Host: r.ReleaseID + "." + r.snapshot.Target.Domain, Path: "/invoke"}).String()
}

func (r productionRelease) status(now time.Time) ProductionReleaseStatus {
	status := r.ProductionReleaseStatus
	if status.State == releaseReady {
		if !r.checkedAt.Valid || now.Sub(r.checkedAt.Time) > 30*time.Second {
			status.State, status.Reason = releaseUncertain, "readiness_observation_expired"
			status.ExecutionRevision = ""
		} else {
			status.URL = r.endpoint()
		}
	} else {
		status.ExecutionRevision = ""
	}
	return status
}

func (s *ProductionReleaseService) status(r productionRelease) ProductionReleaseStatus {
	if r.snapshot.Target != s.target {
		return ProductionReleaseStatus{ReleaseID: r.ReleaseID, PromotionID: r.PromotionID,
			State: releaseFailed, Reason: "production_target_changed"}
	}
	return r.status(time.Now())
}

const productionReleaseColumns = `release_id, promotion_id, app_id, snapshot, execution_profile, worker_uid,
	state, reason, execution_revision, created_at, checked_at`

func readProductionRelease(row pgx.Row, claimed bool) (productionRelease, error) {
	var r productionRelease
	var executionProfile []byte
	fields := []any{&r.ReleaseID, &r.PromotionID, &r.appID, &r.snapshot, &executionProfile, &r.workerUID,
		&r.State, &r.Reason, &r.ExecutionRevision, &r.createdAt, &r.checkedAt}
	if claimed {
		fields = append(fields, &r.leaseID)
	}
	err := row.Scan(fields...)
	if err == nil && len(executionProfile) != 0 {
		err = json.Unmarshal(executionProfile, &r.executionProfile)
	}
	return r, err
}

const selectProductionRelease = `SELECT ` + productionReleaseColumns + ` FROM worker_app_production_releases
	WHERE organization_id = $1 AND project_id = $2 AND promotion_id = $3`

func (s *ProductionReleaseService) Prepare(ctx context.Context, appID, promotionID string,
	req ProductionReleaseRequest,
) (ProductionReleaseStatus, error) {
	ref, err := apppackage.ParseReference(req.Package.Repository + "@" + req.Package.Digest)
	if !releaseAppID.MatchString(appID) || !releaseUUID.MatchString(promotionID) ||
		!releaseUUID.MatchString(req.BuildUUID) || !releaseRevision.MatchString(req.Source) ||
		!projectHandle.MatchString(req.AssignmentID) || req.Package.Sample != "" || err != nil {
		return ProductionReleaseStatus{}, ErrInvalidInput
	}
	req.Package.Repository, _, _ = strings.Cut(ref.String(), "@")
	var release productionRelease
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		app, err := scanApp(tx.QueryRow(ctx, appByID+" FOR UPDATE", s.scope.OrganizationID, s.scope.ProjectID, appID))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrDeploymentNotFound
		}
		if err != nil {
			return err
		}
		if app.DeletionRequested {
			return ErrDeletionPending
		}

		release, err = readProductionRelease(tx.QueryRow(ctx, selectProductionRelease,
			s.scope.OrganizationID, s.scope.ProjectID, promotionID), false)
		if err == nil {
			if release.appID != appID || release.snapshot.Request != req {
				return ErrDeploymentChanged
			}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if !releaseRevision.MatchString(req.TargetRevision) {
			return ErrInvalidInput
		}
		if req.AssignmentID != s.target.AssignmentID {
			return ErrForbidden
		}
		if req.TargetRevision != s.targetRevision {
			return ErrDeploymentChanged
		}
		sum := sha256.Sum256(fmt.Appendf(nil, "%q/%q/%q", s.scope.OrganizationID, s.scope.ProjectID, promotionID))
		_, err = tx.Exec(ctx, `INSERT INTO worker_app_production_releases
			(release_id, organization_id, project_id, app_id, promotion_id, snapshot)
			VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (organization_id, project_id, promotion_id) DO NOTHING`,
			fmt.Sprintf("wpr-%x", sum[:18]), s.scope.OrganizationID, s.scope.ProjectID, appID, promotionID,
			productionSnapshot{Request: req, Target: s.target})
		if err != nil {
			return err
		}
		release, err = readProductionRelease(tx.QueryRow(ctx, selectProductionRelease,
			s.scope.OrganizationID, s.scope.ProjectID, promotionID), false)
		if err == nil && (release.appID != appID || release.snapshot.Request != req) {
			return ErrDeploymentChanged
		}
		return err
	})
	if err != nil {
		return ProductionReleaseStatus{}, err
	}
	return s.status(release), nil
}

func (s *ProductionReleaseService) Get(ctx context.Context, appID, promotionID string) (ProductionReleaseStatus, error) {
	if !releaseAppID.MatchString(appID) || !releaseUUID.MatchString(promotionID) {
		return ProductionReleaseStatus{}, ErrInvalidInput
	}
	release, err := readProductionRelease(s.db.QueryRow(ctx, selectProductionRelease,
		s.scope.OrganizationID, s.scope.ProjectID, promotionID), false)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && release.appID != appID {
		return ProductionReleaseStatus{}, ErrDeploymentNotFound
	}
	if err != nil {
		return ProductionReleaseStatus{}, err
	}
	return s.status(release), nil
}
