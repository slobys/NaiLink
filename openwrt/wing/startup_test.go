// SPDX-License-Identifier: AGPL-3.0-only
package cmd

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/daeuniverse/dae-wing/routercore"
)

func TestRouterStartupGuards(t *testing.T) {
	for _, fail := range []bool{false, true} {
		dir := t.TempDir()
		release := make(chan struct{})
		s := beginRouterStartup(dir, func() error {
			select {
			case <-release:
			case <-time.After(3 * time.Second):
				return errors.New("timeout")
			}
			if fail {
				return errors.New("fixture")
			}
			return nil
		})
		if !routercore.Restoring(dir) || s.reader.Load() == nil {
			t.Fatal("listener must not wait for restore")
		}
		h := s.handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}))
		request := func(query string) *httptest.ResponseRecorder {
			w := httptest.NewRecorder()
			body, _ := json.Marshal(map[string]string{"query": query})
			h.ServeHTTP(w, httptest.NewRequest("POST", "/graphql", strings.NewReader(string(body))))
			return w
		}
		if got := request("{ healthCheck }").Body.String(); !strings.Contains(got, `"healthCheck":1`) {
			t.Fatal(got)
		}
		for _, query := range []string{"mutation M { alias: run(dry:true) }", "{ coreStatus }"} {
			if got := request(query).Body.String(); !strings.Contains(got, `"errors"`) {
				t.Fatalf("accepted %q: %s", query, got)
			}
		}
		if got := request("{ __schema { mutationType { name } } }").Body.String(); !strings.Contains(got, `"mutationType":null`) {
			t.Fatal("startup must not expose mutations", got)
		}
		r := httptest.NewRequest("GET", "/health/ready", nil)
		r.RemoteAddr = "127.0.0.1:1234"
		w := httptest.NewRecorder()
		s.readiness(w, r)
		if !strings.Contains(w.Body.String(), `"phase":"restoring"`) || !strings.Contains(w.Body.String(), `"ready":false`) {
			t.Fatal("premature readiness", w.Body)
		}
		close(release)
		deadline := time.Now().Add(2 * time.Second)
		for routercore.Restoring(dir) && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if routercore.Restoring(dir) || request("{ healthCheck }").Code != http.StatusNoContent {
			t.Fatal("guard retained after completion")
		}
	}
}
