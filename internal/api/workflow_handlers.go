package api

import (
	"net/http"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

func (s *Server) handlePrepareNextAITask(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.PrepareNextRecordInput
	if r.ContentLength > 0 {
		if err := decodeJSONBody(r, &in, 64<<10); err != nil {
			writeServiceError(w, err)
			return
		}
	}
	res, err := s.svc.PrepareNextRecordForAIProcessing(r.Context(), actor, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeferAITask(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.DeferAITaskInput
	if r.ContentLength > 0 {
		if err := decodeJSONBody(r, &in, 64<<10); err != nil {
			writeServiceError(w, err)
			return
		}
	}
	if err := s.svc.DeferAITask(r.Context(), actor, r.PathValue("task_id"), in); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deferred": true, "task_id": r.PathValue("task_id")})
}

func (s *Server) handleDismissRecord(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	rid := r.PathValue("record_id")
	if rid == "" {
		rid = r.PathValue("case_id")
	}
	var in records.DismissRecordInput
	if r.ContentLength > 0 {
		if err := decodeJSONBody(r, &in, 64<<10); err != nil {
			writeServiceError(w, err)
			return
		}
	}
	res, err := s.svc.DismissRecord(r.Context(), actor, rid, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRestoreRecord(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	rid := r.PathValue("record_id")
	if rid == "" {
		rid = r.PathValue("case_id")
	}
	var in records.RestoreRecordInput
	if r.ContentLength > 0 {
		if err := decodeJSONBody(r, &in, 64<<10); err != nil {
			writeServiceError(w, err)
			return
		}
	}
	res, err := s.svc.RestoreRecord(r.Context(), actor, rid, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
