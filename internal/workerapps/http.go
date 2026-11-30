package workerapps

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

var (
	ErrUnauthorized = errors.New("로그인이 필요합니다")
	ErrForbidden    = errors.New("이 프로젝트에 대한 권한이 없습니다")
	ErrInvalidJSON  = errors.New("64 KiB 이내의 올바른 JSON을 입력하세요")
	ErrInvalidInput = errors.New("앱 이름, 승인된 프로필과 앱 패키지를 확인하세요")
)

type ProjectScope struct {
	OrganizationID string
	ProjectID      string
}

// ProjectAccess는 인증 정보를 확인하고 서버가 저장한 조직 및 프로젝트 ID를 반환한다.
type ProjectAccess func(r *http.Request, project string, write bool) (ProjectScope, error)

type RetirementAccess func(r *http.Request, scope ProjectScope, appID, requestID string) error

const deletionRequestHeader = "X-Worker-App-Deletion-Request"

type Registration struct {
	Name    string        `json:"name"`
	Profile string        `json:"profile"`
	Package PackageChoice `json:"package"`
}

type App struct {
	ID                string `json:"id"`
	ProjectID         string `json:"projectId"`
	DeletionRequested bool   `json:"deletionRequested,omitempty"`
	DeletionSupported bool   `json:"deletionSupported,omitempty"`
	Registration
	deletionRequest string
}

type DeployRequest struct {
	Retry           bool           `json:"retry,omitempty"`
	ResourceVersion string         `json:"resourceVersion,omitempty"`
	Package         *PackageChoice `json:"package,omitempty"`
	PoolAssignment  string         `json:"workerPoolAssignmentId,omitempty"`
}

type AppService interface {
	Register(context.Context, ProjectScope, Registration) (App, error)
	List(context.Context, ProjectScope) ([]App, error)
	Status(context.Context, ProjectScope, string) (DevelopmentStatus, error)
	Deploy(context.Context, ProjectScope, string, DeployRequest) (DevelopmentStatus, error)
	LinkTarget(context.Context, ProjectScope, string) (LinkTarget, error)
	Invoke(context.Context, ProjectScope, string, json.RawMessage) (InvocationResult, error)
	Delete(context.Context, ProjectScope, string, func(string) error) (bool, error)
}

func Handler(access ProjectAccess, service AppService, retire RetirementAccess) *http.ServeMux {
	mux := http.NewServeMux()
	const collection = "/projects/{project}/worker-apps"
	const development = collection + "/{app}/environments/development"
	mux.HandleFunc("POST "+collection, scoped(access, true, func(w http.ResponseWriter, r *http.Request, scope ProjectScope) error {
		var request Registration
		if err := decodeRequest(w, r, &request); err != nil {
			return err
		}
		app, err := service.Register(r.Context(), scope, request)
		return respond(w, http.StatusCreated, app, err)
	}))
	mux.HandleFunc("GET "+collection, scoped(access, false, func(w http.ResponseWriter, r *http.Request, scope ProjectScope) error {
		apps, err := service.List(r.Context(), scope)
		if apps == nil {
			apps = []App{}
		}
		for i := range apps {
			apps[i].DeletionSupported = retire != nil
		}
		return respond(w, http.StatusOK, apps, err)
	}))
	mux.HandleFunc("DELETE "+collection+"/{app}", scoped(access, true, func(w http.ResponseWriter, r *http.Request, scope ProjectScope) error {
		if retire == nil {
			return ErrRetirementUnavailable
		}
		appID := r.PathValue("app")
		removed, err := service.Delete(r.Context(), scope, appID, func(requestID string) error {
			return retire(r, scope, appID, requestID)
		})
		if err != nil {
			return err
		}
		if removed {
			w.WriteHeader(http.StatusNoContent)
		} else {
			w.WriteHeader(http.StatusAccepted)
		}
		return nil
	}))
	mux.HandleFunc("GET "+development, scoped(access, false, func(w http.ResponseWriter, r *http.Request, scope ProjectScope) error {
		status, err := service.Status(r.Context(), scope, r.PathValue("app"))
		return respond(w, http.StatusOK, status, err)
	}))
	mux.HandleFunc("PUT "+development, scoped(access, true, func(w http.ResponseWriter, r *http.Request, scope ProjectScope) error {
		var request DeployRequest
		if err := decodeRequest(w, r, &request); err != nil {
			return err
		}
		status, err := service.Deploy(r.Context(), scope, r.PathValue("app"), request)
		return respond(w, http.StatusAccepted, status, err)
	}))
	mux.HandleFunc("POST "+development+"/invoke", scoped(access, true, func(w http.ResponseWriter, r *http.Request, scope ProjectScope) error {
		input, err := io.ReadAll(http.MaxBytesReader(w, r.Body, invocationLimit))
		if err != nil || !json.Valid(input) {
			return ErrInvalidJSON
		}
		result, err := service.Invoke(r.Context(), scope, r.PathValue("app"), input)
		return respond(w, http.StatusOK, result, err)
	}))
	mux.HandleFunc("GET "+development+"/target", scoped(access, false, func(w http.ResponseWriter, r *http.Request, scope ProjectScope) error {
		target, err := service.LinkTarget(r.Context(), scope, r.PathValue("app"))
		if target.DeletionRequested && len(r.Header.Values(deletionRequestHeader)) == 1 {
			target.DeletionVerified = subtle.ConstantTimeCompare([]byte(target.deletionRequest), []byte(r.Header.Get(deletionRequestHeader))) == 1
		}
		return respond(w, http.StatusOK, target, err)
	}))

	return mux
}

func scoped(access ProjectAccess, write bool, handle func(http.ResponseWriter, *http.Request, ProjectScope) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		scope, err := access(r, r.PathValue("project"), write)
		if err == nil {
			if scope.OrganizationID == "" || scope.ProjectID == "" {
				err = ErrForbidden
			} else {
				err = handle(w, r, scope)
			}
		}
		if err == nil {
			return
		}
		code, message := http.StatusInternalServerError, "워커 앱 요청을 처리하지 못했습니다"
		for _, expected := range []struct {
			err  error
			code int
		}{
			{ErrUnauthorized, http.StatusUnauthorized},
			{ErrForbidden, http.StatusForbidden},
			{ErrDeploymentNotFound, http.StatusNotFound},
			{ErrDeploymentChanged, http.StatusConflict},
			{ErrInvalidInput, http.StatusBadRequest},
			{ErrInvalidJSON, http.StatusBadRequest},
			{ErrDeploymentNotReady, http.StatusConflict},
			{ErrInvocation, http.StatusBadGateway},
			{ErrAppInUse, http.StatusConflict},
			{ErrProductionReleaseRetained, http.StatusConflict},
			{ErrDeletionPending, http.StatusConflict},
			{ErrRetirementUnavailable, http.StatusServiceUnavailable},
		} {
			if errors.Is(err, expected.err) {
				code, message = expected.code, expected.err.Error()
				break
			}
		}
		_ = respond(w, code, map[string]string{"error": message}, nil)
	}
}

func decodeRequest(w http.ResponseWriter, r *http.Request, into any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		return ErrInvalidInput
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		return ErrInvalidInput
	}
	return nil
}

func respond(w http.ResponseWriter, code int, value any, err error) error {
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
	return nil
}
