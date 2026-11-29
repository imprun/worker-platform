package workerapps

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/util/validation"
)

// DevelopmentPool is an operator-configured catalog entry. Profiles are
// resolved in the Run API's configured development namespace.
type DevelopmentPool struct {
	OrganizationID string `json:"organizationId"`
	ID             string `json:"id"`
	DisplayName    string `json:"displayName"`
	Profile        string `json:"profile"`
}

type PoolChoice struct {
	WorkerPoolID string `json:"workerPoolId"`
	DisplayName  string `json:"displayName"`
	Profile      string `json:"profile"`
	AssignmentID string `json:"workerPoolAssignmentId,omitempty"`
}

type poolBinding struct {
	id         string
	poolID     string
	profile    string
	profileUID string
	generation int64
}

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ConfigureDevelopmentPools installs the operator's catalog before serving.
func (s *Service) ConfigureDevelopmentPools(namespace string, entries []DevelopmentPool) error {
	if len(entries) == 0 {
		return nil
	}
	if len(validation.IsDNS1123Label(namespace)) != 0 {
		return errors.New("워커풀 카탈로그에 배포 네임스페이스가 필요합니다")
	}
	byOrg := make(map[string][]DevelopmentPool)
	for _, entry := range entries {
		entry.DisplayName = strings.TrimSpace(entry.DisplayName)
		if entry.OrganizationID == "" || entry.DisplayName == "" ||
			len(validation.IsDNS1123Label(entry.ID)) != 0 ||
			len(validation.IsDNS1123Subdomain(entry.Profile)) != 0 {
			return errors.New("워커풀 카탈로그의 조직, ID, 표시 이름과 프로필을 확인하세요")
		}
		for _, existing := range byOrg[entry.OrganizationID] {
			if existing.ID == entry.ID || existing.Profile == entry.Profile {
				return errors.New("한 조직의 워커풀 ID와 프로필은 중복될 수 없습니다")
			}
		}
		byOrg[entry.OrganizationID] = append(byOrg[entry.OrganizationID], entry)
	}
	s.poolNamespace = namespace
	s.poolCatalog = byOrg
	return nil
}

func (s *Service) poolChoice(org string, binding poolBinding) (PoolChoice, bool) {
	for _, pool := range s.poolCatalog[org] {
		if pool.ID == binding.poolID && pool.Profile == binding.profile {
			return PoolChoice{pool.ID, pool.DisplayName, pool.Profile, binding.id}, true
		}
	}
	return PoolChoice{}, false
}

func (s *Service) PoolChoices(ctx context.Context, scope ProjectScope, includeCandidates bool) ([]PoolChoice, error) {
	catalog := s.poolCatalog[scope.OrganizationID]
	if len(catalog) == 0 {
		return nil, ErrDeploymentNotFound
	}
	rows, err := s.db.Query(ctx, `SELECT worker_pool_id, profile, assignment_id
		FROM worker_pool_assignments WHERE organization_id = $1 AND project_id = $2`,
		scope.OrganizationID, scope.ProjectID)
	if err != nil {
		return nil, err
	}
	bindings, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (poolBinding, error) {
		var binding poolBinding
		err := row.Scan(&binding.poolID, &binding.profile, &binding.id)
		return binding, err
	})
	if err != nil {
		return nil, err
	}
	assigned := make(map[string]PoolChoice, len(bindings))
	for _, binding := range bindings {
		if choice, ok := s.poolChoice(scope.OrganizationID, binding); ok {
			assigned[choice.WorkerPoolID] = choice
		}
	}
	choices := make([]PoolChoice, 0, len(catalog))
	for _, pool := range catalog {
		if choice, ok := assigned[pool.ID]; ok {
			choices = append(choices, choice)
		} else if includeCandidates {
			choices = append(choices, PoolChoice{WorkerPoolID: pool.ID, DisplayName: pool.DisplayName, Profile: pool.Profile})
		}
	}
	return choices, nil
}

func (s *Service) AssignDevelopmentPool(ctx context.Context, scope ProjectScope, poolID string) (PoolChoice, error) {
	var pool DevelopmentPool
	for _, entry := range s.poolCatalog[scope.OrganizationID] {
		if entry.ID == poolID {
			pool = entry
			break
		}
	}
	if pool.ID == "" {
		return PoolChoice{}, ErrDeploymentNotFound
	}
	profile, object, err := s.readWorkerProfile(ctx, s.poolNamespace, pool.Profile)
	if err != nil {
		return PoolChoice{}, err
	}
	if profile.Validate() != nil || object.GetUID() == "" {
		return PoolChoice{}, ErrInvalidInput
	}
	id, _, err := deploymentIdentity(scope.OrganizationID, scope.ProjectID, poolID)
	if err != nil {
		return PoolChoice{}, err
	}
	id = "pool-" + strings.TrimPrefix(id, "app-")
	_, err = s.db.Exec(ctx, `INSERT INTO worker_pool_assignments
		(organization_id, project_id, worker_pool_id, assignment_id, profile, profile_uid, profile_generation)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT DO NOTHING`,
		scope.OrganizationID, scope.ProjectID, poolID, id, pool.Profile, string(object.GetUID()), object.GetGeneration())
	if err != nil {
		return PoolChoice{}, err
	}
	binding, err := s.findPoolBinding(ctx, s.db, scope, id, "")
	if err != nil {
		return PoolChoice{}, err
	}
	if binding.profile != pool.Profile || binding.profileUID != string(object.GetUID()) ||
		binding.generation != object.GetGeneration() {
		return PoolChoice{}, ErrDeploymentChanged
	}
	return PoolChoice{pool.ID, pool.DisplayName, pool.Profile, id}, nil
}

func (s *Service) findPoolBinding(ctx context.Context, db rowQuerier, scope ProjectScope, id, profile string) (poolBinding, error) {
	var binding poolBinding
	if len(s.poolCatalog[scope.OrganizationID]) == 0 {
		return binding, ErrDeploymentNotFound
	}
	const query = `SELECT assignment_id, worker_pool_id, profile, profile_uid, profile_generation
		FROM worker_pool_assignments WHERE organization_id = $1 AND project_id = $2`
	var row pgx.Row
	if id != "" {
		row = db.QueryRow(ctx, query+` AND assignment_id = $3`, scope.OrganizationID, scope.ProjectID, id)
	} else {
		poolID := ""
		for _, pool := range s.poolCatalog[scope.OrganizationID] {
			if pool.Profile == profile {
				poolID = pool.ID
				break
			}
		}
		if poolID == "" {
			return binding, ErrDeploymentNotFound
		}
		row = db.QueryRow(ctx, query+` AND worker_pool_id = $3`, scope.OrganizationID, scope.ProjectID, poolID)
	}
	err := row.Scan(&binding.id, &binding.poolID, &binding.profile, &binding.profileUID, &binding.generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return binding, ErrDeploymentNotFound
	}
	if err == nil {
		if _, ok := s.poolChoice(scope.OrganizationID, binding); !ok {
			return binding, ErrDeploymentNotFound
		}
	}
	return binding, err
}
