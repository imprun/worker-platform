package workerapps

import "net/http"

func RegisterPoolRoutes(mux *http.ServeMux, projectAccess, administratorAccess ProjectAccess, service *Service) {
	const project = "/projects/{project}"
	const assignments = project + "/worker-pool-assignments"
	mux.HandleFunc("GET "+assignments, scoped(projectAccess, false, func(w http.ResponseWriter, r *http.Request, scope ProjectScope) error {
		if err := checkDevelopmentEnvironment(r); err != nil {
			return err
		}
		choices, err := service.PoolChoices(r.Context(), scope, false)
		return respond(w, http.StatusOK, choices, err)
	}))
	mux.HandleFunc("GET "+project+"/worker-pool-candidates", scoped(administratorAccess, false, func(w http.ResponseWriter, r *http.Request, scope ProjectScope) error {
		if err := checkDevelopmentEnvironment(r); err != nil {
			return err
		}
		choices, err := service.PoolChoices(r.Context(), scope, true)
		return respond(w, http.StatusOK, choices, err)
	}))
	mux.HandleFunc("PUT "+assignments+"/{pool}", scoped(administratorAccess, false, func(w http.ResponseWriter, r *http.Request, scope ProjectScope) error {
		if err := checkDevelopmentEnvironment(r); err != nil {
			return err
		}
		choice, err := service.AssignDevelopmentPool(r.Context(), scope, r.PathValue("pool"))
		return respond(w, http.StatusOK, choice, err)
	}))
}

func checkDevelopmentEnvironment(r *http.Request) error {
	if environment := r.URL.Query().Get("environment"); environment != "" && environment != "development" {
		return ErrInvalidInput
	}
	return nil
}
