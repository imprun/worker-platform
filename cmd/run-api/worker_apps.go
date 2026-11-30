package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"

	"github.com/imprun/worker-platform/internal/platform"
	"github.com/imprun/worker-platform/internal/workerapps"
	"github.com/jackc/pgx/v5/pgxpool"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
)

type workerAppConfig struct {
	PlatformURL string                       `json:"platformURL"`
	Domain      string                       `json:"developmentDomain"`
	EchoPackage string                       `json:"echoPackage"`
	Gateway     platform.GatewayRef          `json:"gateway"`
	Router      platform.RouterRef           `json:"router"`
	Projects    []workerAppProject           `json:"projects"`
	WorkerPools []workerapps.DevelopmentPool `json:"workerPools,omitempty"`
}

type workerAppProject struct {
	OrganizationID   string   `json:"organizationId"`
	ProjectID        string   `json:"projectId"`
	ApprovedProfiles []string `json:"approvedProfiles"`
}

// 앱 ID를 개발 호스트의 한 DNS 레이블로 사용한다.
var appHostnameLabel = regexp.MustCompile(`^app-[a-f0-9]{36}$`)

func newWorkerKubeClient() (dynamic.Interface, error) {
	config, err := rest.InClusterConfig()
	if err != nil {
		return nil, errors.New("워커 앱 Kubernetes 서비스 계정을 구성할 수 없습니다")
	}
	return dynamic.NewForConfig(config)
}

func openWorkerApps(ctx context.Context, configFile, dsnFile, namespace string, restricted bool, newKubeClient func() (dynamic.Interface, error)) (http.Handler, *pgxpool.Pool, error) {
	data, err := os.ReadFile(configFile)
	if err != nil {
		return nil, nil, errors.New("워커 앱 설정을 읽을 수 없습니다")
	}
	var config workerAppConfig
	if err := json.Unmarshal(data, &config); err != nil || config.Domain == "" || len(config.Projects) == 0 {
		return nil, nil, errors.New("워커 앱 개발 도메인과 프로젝트 설정을 확인하세요")
	}
	access, retire, err := workerapps.PlatformProjectAccess(config.PlatformURL)
	if err != nil {
		return nil, nil, err
	}
	catalogOrgs := make(map[string]bool)
	for _, entry := range config.WorkerPools {
		catalogOrgs[entry.OrganizationID] = true
	}
	projects := make(map[workerapps.ProjectScope][]string, len(config.Projects))
	for _, project := range config.Projects {
		key := workerapps.ProjectScope{OrganizationID: project.OrganizationID, ProjectID: project.ProjectID}
		_, duplicate := projects[key]
		if project.OrganizationID == "" || project.ProjectID == "" || duplicate ||
			len(project.ApprovedProfiles) == 0 && !catalogOrgs[project.OrganizationID] {
			return nil, nil, errors.New("워커 앱 프로젝트 설정이 누락되었거나 중복되었습니다")
		}
		projects[key] = project.ApprovedProfiles
	}
	kube, err := newKubeClient()
	if err != nil {
		return nil, nil, err
	}
	pool, err := openWorkerAppsPool(ctx, dsnFile)
	if err != nil {
		return nil, nil, err
	}
	openService := workerapps.NewService
	if restricted {
		openService = workerapps.NewRestrictedService
	}
	service, err := openService(ctx, pool, kube, func(_ context.Context, scope workerapps.ProjectScope, id string) (workerapps.DevelopmentTarget, error) {
		profiles, ok := projects[scope]
		if !ok {
			return workerapps.DevelopmentTarget{}, workerapps.ErrForbidden
		}
		if !appHostnameLabel.MatchString(id) {
			return workerapps.DevelopmentTarget{}, workerapps.ErrInvalidInput
		}
		return workerapps.DevelopmentTarget{
			Namespace: namespace, ApprovedProfiles: profiles, EchoPackage: config.EchoPackage,
			Trigger: platform.HTTPTrigger{
				Hostname: id + "." + config.Domain,
				Gateway:  config.Gateway, Router: config.Router,
			},
		}, nil
	})
	if err != nil {
		pool.Close()
		if restricted {
			return nil, nil, fmt.Errorf("verify restricted Worker Apps PostgreSQL schema: %w", err)
		}
		return nil, nil, errors.New("워커 앱 PostgreSQL 스키마를 준비할 수 없습니다")
	}
	restrictProjects := func(resolve workerapps.ProjectAccess) workerapps.ProjectAccess {
		return func(r *http.Request, project string, write bool) (workerapps.ProjectScope, error) {
			scope, err := resolve(r, project, write)
			if _, configured := projects[scope]; err == nil && !configured {
				return workerapps.ProjectScope{}, workerapps.ErrForbidden
			}
			return scope, err
		}
	}
	projectAccess := restrictProjects(access)
	mux := workerapps.Handler(projectAccess, service, retire)
	if len(config.WorkerPools) != 0 {
		err := service.RequirePoolAssignmentWrites(ctx)
		if err == nil {
			err = service.ConfigureDevelopmentPools(namespace, config.WorkerPools)
		}
		var poolAccess workerapps.ProjectAccess
		if err == nil {
			poolAccess, err = workerapps.PlatformWorkerPoolAccess(config.PlatformURL)
		}
		if err != nil {
			pool.Close()
			return nil, nil, err
		}
		workerapps.RegisterPoolRoutes(mux, projectAccess, restrictProjects(poolAccess), service)
	}
	return mux, pool, nil
}
