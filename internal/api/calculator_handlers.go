package api

import (
	"net/http"

	"github.com/arran4/records"
	"github.com/arran4/records/internal/domain"
)

func (s *Server) handleAllocationPreview(w http.ResponseWriter, r *http.Request, _ *domain.Actor) {
	var in records.AllocationPreviewInput
	if err := decodeJSONBody(r, &in, 1<<20); err != nil {
		writeServiceError(w, err)
		return
	}
	out := records.CalculateAllocationPreview(in)
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetBalances(w http.ResponseWriter, r *http.Request, actor *domain.Actor) {
	out, err := s.svc.GetAccountBalances(r.Context(), actor)
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}
