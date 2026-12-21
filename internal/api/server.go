// Package api is the small HTTP surface: assignment, exposure/metric
// ingestion, config publish and experiment results.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/analysis"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/exposure"
)

// Server wires the components. Store may be the memory sink or ClickHouse.
type Server struct {
	Client    *assign.Client
	Publisher *assign.Publisher
	Logger    *exposure.Logger
	Store     exposure.Store
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /assign", s.assign)
	mux.HandleFunc("GET /config", s.getConfig)
	mux.HandleFunc("PUT /config", s.putConfig)
	mux.HandleFunc("POST /exposure", s.exposure)
	mux.HandleFunc("POST /metric", s.metric)
	mux.HandleFunc("GET /results/{exp}", s.results)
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

// GET /assign?unit=U            -> every running experiment for U
// GET /assign?unit=U&exp=E      -> just E (404 when not in it)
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

// PUT /config publishes a new version (version 0 = auto-increment).
func (s *Server) putConfig(w http.ResponseWriter, r *http.Request) {
	var cfg assign.Config
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeErr(w, 400, err)
		return
	}
	stored, err := s.Publisher.Publish(r.Context(), &cfg)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, stored)
}

func (s *Server) exposure(w http.ResponseWriter, r *http.Request) {
	var e exposure.Exposure
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		writeErr(w, 400, err)
		return
	}
	if e.Unit == "" || e.Exp == "" || e.Variant == "" {
		writeJSON(w, 400, map[string]string{"error": "unit, exp, variant are required"})
		return
	}
	s.Logger.LogExposure(e)
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) metric(w http.ResponseWriter, r *http.Request) {
	var m exposure.Metric
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		writeErr(w, 400, err)
		return
	}
	if m.Unit == "" || m.Metric == "" {
		writeJSON(w, 400, map[string]string{"error": "unit and metric are required"})
		return
	}
	s.Logger.LogMetric(m)
	w.WriteHeader(http.StatusAccepted)
}

// GET /results/{exp}?metric=M&control=C&alpha=0.05&tau=0.2
//
//	&guardrail=latency_ms:50:lower  (metric:margin:higher|lower, repeatable)
func (s *Server) results(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	req := analysis.Request{Experiment: r.PathValue("exp"), Metric: q.Get("metric"), Control: q.Get("control")}
	if req.Metric == "" {
		writeJSON(w, 400, map[string]string{"error": "metric is required"})
		return
	}
	req.Alpha, _ = strconv.ParseFloat(q.Get("alpha"), 64)
	req.Tau, _ = strconv.ParseFloat(q.Get("tau"), 64)
	for _, g := range q["guardrail"] {
		spec, err := analysis.ParseGuardrail(g)
		if err != nil {
			writeErr(w, 400, err)
			return
		}
		req.Guardrails = append(req.Guardrails, spec)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	res, err := analysis.Analyze(ctx, s.Store, s.Client.Config(), req)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, res)
}
