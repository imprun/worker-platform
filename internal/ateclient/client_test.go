package ateclient

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/imprun/worker-platform/internal/apppackage"
	ate "go.ate.dev/substrate/api/ateapi/v1"
)

func TestReadyRequiresExactlyOneExpectedExecutionRevision(t *testing.T) {
	const revision = "3333333333333333333333333333333333333333333333333333333333333333"
	actor := &ate.ObjectRef{Atespace: "workspace", Name: "expected-actor"}
	for _, tc := range []struct {
		name, expected string
		headers        []string
		ready          bool
	}{
		{name: "legacy", ready: true},
		{name: "matching revision", expected: revision, headers: []string{revision}, ready: true},
		{name: "missing", expected: revision},
		{name: "wrong", expected: revision, headers: []string{"different-revision"}},
		{name: "ambiguous", expected: revision, headers: []string{revision, revision}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/readyz" ||
					r.Header.Get("ate-target-actor") != "workspace/expected-actor" ||
					r.Header.Get(apppackage.ExecutionRevisionHeader) != "" {
					t.Error("readiness probe sent the wrong target or supplied its own proof")
				}
				for _, header := range tc.headers {
					w.Header().Add(apppackage.ExecutionRevisionHeader, header)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			endpoint, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			client := &Client{probe: routerProbe{endpoint: *endpoint, client: server.Client()}}
			ready, err := client.Ready(t.Context(), actor, tc.expected)
			if ready != tc.ready || (err == nil) != tc.ready {
				t.Fatalf("unexpected readiness: %v, %v", ready, err)
			}
		})
	}
}
