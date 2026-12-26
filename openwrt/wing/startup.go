// SPDX-License-Identifier: AGPL-3.0-only
package cmd

import (
	"net/http"
	"sync/atomic"

	"github.com/daeuniverse/dae-wing/graphql"
	"github.com/daeuniverse/dae-wing/routercore"
	"github.com/graph-gophers/graphql-go/relay"
	"github.com/sirupsen/logrus"
)

type routerStartup struct {
	reader atomic.Pointer[relay.Handler]
}

func beginRouterStartup(directory string, restore func() error) *routerStartup {
	s := &routerStartup{}
	run := func() {
		if err := restore(); err != nil {
			logrus.Warnln("Failed to restore last running state:", err)
		}
	}
	// Fall back to synchronous restoration if either guard is unavailable.
	lock, err := routercore.RestoreLock(directory, true)
	if err != nil {
		run()
		return s
	}
	schema, err := graphql.RouterStartupSchema()
	if err != nil {
		lock.Close()
		run()
		return s
	}
	s.reader.Store(&relay.Handler{Schema: schema})
	go func() {
		defer lock.Close()
		run()
		s.reader.Store(nil)
	}()
	return s
}

func (s *routerStartup) handler(normal http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if reader := s.reader.Load(); reader != nil {
			reader.ServeHTTP(w, r)
			return
		}
		normal.ServeHTTP(w, r)
	})
}

func (s *routerStartup) readiness(w http.ResponseWriter, r *http.Request) {
	serveRouterReadiness(w, r, s.reader.Load() != nil)
}
