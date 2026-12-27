// Package api is the small HTTP surface: assignment, the config (polled or
// pushed over server-sent events) and the admin (control-plane) API.
package api

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/admin"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/auth"
)

// Server wires the components.
// Admin and Auth are set only on instances that serve the admin API; serving
// instances leave them nil and only read config. TokenEndpoint, when set, is
// the OAuth 2.0 token endpoint (POST /oauth/token) that issues the access
// tokens Auth verifies.
type Server struct {
	Client        *assign.Client
	Admin         *admin.Service
	Auth          auth.Authenticator
	TokenEndpoint http.Handler
	// Heartbeat is the idle interval of /config/stream (0 = DefaultHeartbeat).
	Heartbeat time.Duration
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /assign", s.assign)
	mux.HandleFunc("GET /config", s.getConfig)
	mux.HandleFunc("GET /config/stream", s.configStream)
	if s.Admin != nil && s.Auth != nil {
		s.adminRoutes(mux)
	}
	if s.TokenEndpoint != nil {
		mux.Handle("POST /oauth/token", s.TokenEndpoint)
	}
	// For operators: how this instance keeps its config in sync. Keep it off
	// the public route of any load balancer in front of the service.
	mux.HandleFunc("GET /internal/sync", s.syncStatus)
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// GET /assign?unit=U            -> every live experiment for U
// GET /assign?unit=U&exp=E      -> just E (404 when unknown, ready or cancelled)
func (s *Server) assign(w http.ResponseWriter, r *http.Request) {
	unit := r.URL.Query().Get("unit")
	if unit == "" {
		writeJSON(w, 400, map[string]string{"error": "unit is required"})
		return
	}
	if exp := r.URL.Query().Get("exp"); exp != "" {
		a, ok := s.Client.Config().Assign(exp, unit)
		if !ok {
			writeJSON(w, 404, map[string]any{"unit": unit, "experiment": exp, "assigned": false,
				"inHoldout": s.Client.Config().InHoldout(unit)})
			return
		}
		writeJSON(w, 200, a)
		return
	}
	writeJSON(w, 200, s.Client.Evaluate(unit))
}

func (s *Server) getConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, s.Client.Config())
}

// GET /internal/sync: this instance's config version and how it got it.
func (s *Server) syncStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, s.Client.Stats())
}
