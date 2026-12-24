package api

import (
	"encoding/json"
	"net/http"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

func (s *Server) handleGetGuide(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	ck := r.URL.Query().Get("context_kind")
	tid := r.URL.Query().Get("target_id")
	doc, err := s.svc.GetScopeGuide(r.Context(), actor, ck, tid)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"guide":     doc,
		"templates": records.GuideStarterTemplates(),
	})
}

func (s *Server) handleSaveGuide(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	var in records.SaveGuideInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeServiceError(w, domain.ValidationError("invalid_json", "invalid request body", nil))
		return
	}
	doc, err := s.svc.SaveScopeGuide(r.Context(), actor, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) handleRestoreGuideVersion(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	noteID := r.PathValue("id")
	var req struct {
		Version         int64  `json:"version"`
		ExpectedVersion *int64 `json:"expected_version,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeServiceError(w, domain.ValidationError("invalid_json", "invalid request body", nil))
		return
	}
	doc, err := s.svc.RestoreGuideVersion(r.Context(), actor, noteID, req.Version, req.ExpectedVersion)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) handleProposeGuideEdit(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	noteID := r.PathValue("id")
	var in records.ProposeGuideEditInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in); err != nil {
		writeServiceError(w, domain.ValidationError("invalid_json", "invalid request body", nil))
		return
	}
	prop, err := s.svc.ProposeGuideEdit(r.Context(), actor, noteID, in)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, prop)
}

func (s *Server) handleAcceptGuideProposal(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	doc, err := s.svc.AcceptGuideProposal(r.Context(), actor, r.PathValue("id"))
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, doc)
}

func (s *Server) handleRejectGuideProposal(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	if err := s.svc.RejectGuideProposal(r.Context(), actor, r.PathValue("id")); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "rejected"})
}
