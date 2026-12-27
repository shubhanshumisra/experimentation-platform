package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/admin"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/auth"
)

// adminRoutes mounts the control-plane API. Every route needs one scope
// (auth.ScopeFor), granted by the scopes in the caller's OAuth 2.0 access token.
//
//	GET  /admin/experiments                     experiments.read
//	GET  /admin/experiments/{key}               experiments.read
//	GET  /admin/experiments/{key}/history       experiments.read
//	POST /admin/experiments                     experiments.write  (register)
//	PUT  /admin/experiments/{key}               experiments.write  (edit while ready)
//	POST /admin/experiments/{key}/cancel        experiments.write
//	POST /admin/experiments/{key}/start         experiments.start
//	POST /admin/experiments/{key}/arms          experiments.arms   (set one arm's behaviour)
//	POST /admin/experiments/{key}/pause|resume|reshuffle   experiments.arms
//	POST /admin/experiments/{key}/scale|graduate           experiments.scale
//	POST /admin/experiments/{key}/kill          experiments.kill
func (s *Server) adminRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /admin/experiments", s.authorized(auth.ScopeRead, s.listExperiments))
	mux.HandleFunc("GET /admin/experiments/{key}", s.authorized(auth.ScopeRead, s.getExperiment))
	mux.HandleFunc("GET /admin/experiments/{key}/history", s.authorized(auth.ScopeRead, s.experimentHistory))
	mux.HandleFunc("POST /admin/experiments", s.authorized(auth.ScopeWrite, s.command(assign.ActRegister)))
	mux.HandleFunc("PUT /admin/experiments/{key}", s.authorized(auth.ScopeWrite, s.command(assign.ActEdit)))
	for path, act := range map[string]assign.Action{
		"cancel": assign.ActCancel, "start": assign.ActStart, "arms": assign.ActSetArm,
		"pause": assign.ActPause, "resume": assign.ActResume, "reshuffle": assign.ActReshuffle,
		"scale": assign.ActScale, "graduate": assign.ActGraduate, "kill": assign.ActKill,
	} {
		mux.HandleFunc("POST /admin/experiments/{key}/"+path, s.authorized(auth.ScopeFor(act), s.command(act)))
	}
}

type principalKey struct{}

// authorized authenticates the caller and checks one scope: 401 without a
// valid identity, 403 without the scope.
func (s *Server) authorized(scope string, h func(http.ResponseWriter, *http.Request, auth.Principal)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := s.Auth.Authenticate(r)
		if err != nil {
			writeErr(w, http.StatusUnauthorized, err)
			return
		}
		if !p.Has(scope) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "missing scope " + scope, "scope": scope})
			return
		}
		h(w, r, p)
	}
}

func (s *Server) listExperiments(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	cfg, err := s.Admin.Experiments(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, 200, map[string]any{"configVersion": cfg.Version, "experiments": cfg.Experiments})
}

func (s *Server) getExperiment(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	cfg, err := s.Admin.Experiments(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	i := cfg.Find(r.PathValue("key"))
	if i < 0 {
		writeErr(w, http.StatusNotFound, admin.ErrNotFound)
		return
	}
	writeJSON(w, 200, cfg.Experiments[i])
}

func (s *Server) experimentHistory(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	h, err := s.Admin.History(r.Context(), r.PathValue("key"))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if len(h) == 0 {
		// Experiments from the seed config exist without any recorded change.
		cfg, err := s.Admin.Experiments(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if cfg.Find(r.PathValue("key")) < 0 {
			writeErr(w, http.StatusNotFound, admin.ErrNotFound)
			return
		}
		h = []assign.Change{}
	}
	writeJSON(w, 200, map[string]any{"experiment": r.PathValue("key"), "changes": h})
}

// commandBody is the JSON body of every admin write.
type commandBody struct {
	Reason   string `json:"reason"`
	Revision int64  `json:"revision"`
	// For register and edit: the experiment definition, inline.
	assign.Experiment
	// For set-arm.
	Arm       string `json:"arm"`
	Behaviour string `json:"behaviour"`
	// For scale and graduate.
	Winner string `json:"winner"`
}

// command handles one lifecycle action. The optional Idempotency-Key header
// makes a retried or double-clicked request apply once.
func (s *Server) command(act assign.Action) func(http.ResponseWriter, *http.Request, auth.Principal) {
	return func(w http.ResponseWriter, r *http.Request, p auth.Principal) {
		var b commandBody
		if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		cmd := admin.Command{
			Experiment: r.PathValue("key"), Action: act, Revision: b.Revision,
			Actor: p.Client, Reason: b.Reason, IdempotencyKey: r.Header.Get("Idempotency-Key"),
			Input: assign.Input{Arm: b.Arm, Behaviour: b.Behaviour, Winner: b.Winner},
		}
		if act == assign.ActRegister || act == assign.ActEdit {
			spec := b.Experiment
			if act == assign.ActEdit && spec.Key == "" {
				spec.Key = cmd.Experiment
			}
			cmd.Input.Spec = &spec
		}
		out, err := s.Admin.Do(r.Context(), cmd)
		if err != nil {
			writeCommandErr(w, err)
			return
		}
		code := http.StatusOK
		if act == assign.ActRegister && !out.Replayed {
			code = http.StatusCreated
		}
		writeJSON(w, code, out)
	}
}

func writeCommandErr(w http.ResponseWriter, err error) {
	var rev *admin.RevisionError
	var tr *assign.TransitionError
	switch {
	case errors.As(err, &rev):
		writeJSON(w, http.StatusConflict, map[string]any{"error": err.Error(), "currentRevision": rev.Have})
	case errors.As(err, &tr):
		writeErr(w, http.StatusConflict, err)
	case errors.Is(err, admin.ErrExists):
		writeErr(w, http.StatusConflict, err)
	case errors.Is(err, admin.ErrNotFound):
		writeErr(w, http.StatusNotFound, err)
	case errors.Is(err, admin.ErrReasonRequired), errors.Is(err, assign.ErrInvalid):
		writeErr(w, http.StatusBadRequest, err)
	case errors.Is(err, admin.ErrKeyReused):
		writeErr(w, http.StatusUnprocessableEntity, err)
	case errors.Is(err, admin.ErrBusy):
		writeErr(w, http.StatusServiceUnavailable, err)
	default:
		writeErr(w, http.StatusInternalServerError, err)
	}
}
