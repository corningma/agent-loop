package server

import (
	"errors"
	"io"
	"net/http"

	"github.com/corningma/agent-loop/core"
)

// handleAnswer delivers a choose-node answer to a blocked run.
//
// Request:  POST /v1/flows/{name}/answer  {"runId":"...","value":"train"}
// Response: 202 when the run accepted it, 409 when nothing is waiting (a stale
// tab, or a run that already finished), 400 when the value was not one of the
// options that were presented.
//
// 202 rather than 200 on purpose: the answer is queued to the waiting node, not
// yet applied to the flow.
func (s *Server) handleAnswer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RunID string `json:"runId"`
		Value string `json:"value"`
	}
	if err := decodeBody(r, s.cfg.MaxBodyBytes, &req); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, string(core.CodeValidationFailed), err.Error())
		return
	}
	if req.RunID == "" {
		writeError(w, http.StatusBadRequest, string(core.CodeValidationFailed), "`runId` is required")
		return
	}
	if req.Value == "" {
		writeError(w, http.StatusBadRequest, string(core.CodeValidationFailed), "`value` is required")
		return
	}

	pending := s.lookupPending(req.RunID)
	if pending == nil {
		// Unknown or already-finished run: accepting the answer would let a stale
		// tab believe it influenced a flow it never touched.
		writeError(w, http.StatusConflict, "NO_PENDING_CHOICE",
			"no choose node is waiting for run "+req.RunID)
		return
	}

	accepted, err := pending.answer(req.Value)
	if err != nil {
		status := http.StatusBadRequest
		if core.CodeOf(err) == core.CodeToolDenied {
			status = http.StatusForbidden
		}
		writeError(w, status, string(core.CodeOf(err)), err.Error())
		return
	}
	if !accepted {
		writeError(w, http.StatusConflict, "NO_PENDING_CHOICE",
			"the run is not currently waiting for a choice (already answered?)")
		return
	}

	writeJSON(w, http.StatusAccepted, map[string]any{"accepted": true})
}
