package httpapis

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/vogo/vage/session/goal"
	"github.com/vogo/vage/session/tree"
)

func goalError(w http.ResponseWriter, err error) {
	status := http.StatusServiceUnavailable
	switch {
	case errors.Is(err, tree.ErrConflict), errors.Is(err, tree.ErrBusy), errors.Is(err, tree.ErrManaged):
		status = 409
	case errors.Is(err, tree.ErrInvalidArgument):
		status = 400
	case errors.Is(err, tree.ErrNotFound):
		status = 404
	case errors.Is(err, tree.ErrTransition), errors.Is(err, tree.ErrTreeFull):
		status = 422
	}
	msg := http.StatusText(status)
	if status != 503 {
		msg = err.Error()
	}
	writeJSON(w, status, map[string]string{"error": msg})
}

func mountGoals(m *http.ServeMux, s tree.GoalStore) {
	get := func(w http.ResponseWriter, r *http.Request) {
		t, err := goal.Read(r.Context(), s, r.PathValue("id"))
		if err != nil {
			goalError(w, err)
			return
		}
		if gid := r.PathValue("gid"); gid != "" {
			n := t.Nodes[gid]
			if n == nil || n.Type != tree.NodeGoal {
				goalError(w, tree.ErrNotFound)
				return
			}
			writeJSON(w, 200, map[string]any{"version": t.Version, "current": t.Focus() == n, "goal": n})
			return
		}
		writeJSON(w, 200, goal.List(t))
	}
	m.HandleFunc("GET /v1/sessions/{id}/goals", get)
	m.HandleFunc("GET /v1/sessions/{id}/goals/{gid}", get)
	m.HandleFunc("POST /v1/sessions/{id}/goals/changes", func(w http.ResponseWriter, r *http.Request) {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
		dec.DisallowUnknownFields()
		var b tree.Batch
		if dec.Decode(&b) != nil || dec.Decode(&struct{}{}) != io.EOF {
			goalError(w, tree.ErrInvalidArgument)
			return
		}
		result, err := s.Apply(r.Context(), r.PathValue("id"), b)
		if err != nil {
			goalError(w, err)
			return
		}
		writeJSON(w, 200, result)
	})
}

func withGoalLease(s tree.GoalStore, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, release, err := s.Lease(r.Context(), r.PathValue("id"))
		if err != nil {
			goalError(w, err)
			return
		}
		defer release()
		next(w, r.WithContext(ctx))
	}
}
