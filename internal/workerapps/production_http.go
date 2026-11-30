package workerapps

import (
	"context"
	"crypto/subtle"
	"net/http"
)

type productionReleaseAPI interface {
	Target(context.Context, string) (ProductionReleaseTarget, error)
	Prepare(context.Context, string, string, ProductionReleaseRequest) (ProductionReleaseStatus, error)
	Get(context.Context, string, string) (ProductionReleaseStatus, error)
}

// ProductionReleaseHandler belongs only on the private service listener.
func ProductionReleaseHandler(service *ProductionReleaseService, token string) http.Handler {
	return productionReleaseHandler(service, service.scope, token)
}

func productionReleaseHandler(service productionReleaseAPI, scope ProjectScope, token string) http.Handler {
	mux := http.NewServeMux()
	const base = "/projects/{project}/worker-apps/{app}/environments/production"
	const path = base + "/releases/{promotion}"
	principal := []byte("Bearer " + token)
	access := func(r *http.Request, project string, _ bool) (ProjectScope, error) {
		if len(token) < 32 || len(r.Header.Values("Authorization")) != 1 ||
			subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), principal) != 1 {
			return ProjectScope{}, ErrUnauthorized
		}
		if project != scope.ProjectID {
			return ProjectScope{}, ErrForbidden
		}
		return scope, nil
	}
	mux.HandleFunc("GET "+base+"/target", scoped(access, false, func(w http.ResponseWriter, r *http.Request, _ ProjectScope) error {
		target, err := service.Target(r.Context(), r.PathValue("app"))
		w.Header().Set("Cache-Control", "no-store")
		return respond(w, http.StatusOK, target, err)
	}))
	mux.HandleFunc("PUT "+path, scoped(access, true, func(w http.ResponseWriter, r *http.Request, _ ProjectScope) error {
		var request ProductionReleaseRequest
		if err := decodeRequest(w, r, &request); err != nil {
			return err
		}
		release, err := service.Prepare(r.Context(), r.PathValue("app"), r.PathValue("promotion"), request)
		return respond(w, http.StatusAccepted, release, err)
	}))
	mux.HandleFunc("GET "+path, scoped(access, false, func(w http.ResponseWriter, r *http.Request, _ ProjectScope) error {
		release, err := service.Get(r.Context(), r.PathValue("app"), r.PathValue("promotion"))
		return respond(w, http.StatusOK, release, err)
	}))
	return mux
}
