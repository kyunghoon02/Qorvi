package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/qorvi/qorvi/apps/api/internal/service"
)

const screeningRequestBodyLimit = 64 << 10

type screeningBatchRequest struct {
	Addresses []string `json:"addresses"`
}

func (s *Server) handleScreenAddress(w http.ResponseWriter, r *http.Request) {
	s.writeScreeningResponse(w, r, []string{r.PathValue("address")})
}

func (s *Server) handleScreenAddresses(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, screeningRequestBodyLimit)

	var request screeningBatchRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeJSON(w, http.StatusBadRequest, errorEnvelope("INVALID_ARGUMENT", "request body must be JSON with an addresses array", "", tierFromHeader(r)))
		return
	}

	s.writeScreeningResponse(w, r, request.Addresses)
}

func (s *Server) writeScreeningResponse(w http.ResponseWriter, r *http.Request, addresses []string) {
	response, err := s.screening.ScreenAddresses(r.Context(), addresses)
	switch {
	case errors.Is(err, service.ErrScreeningInvalidRequest):
		message := strings.TrimPrefix(err.Error(), service.ErrScreeningInvalidRequest.Error()+": ")
		writeJSON(w, http.StatusBadRequest, errorEnvelope("INVALID_ARGUMENT", message, "", tierFromHeader(r)))
		return
	case errors.Is(err, service.ErrScreeningUnavailable):
		// 503, not an empty 200: without a stored list there is no answer.
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("UNAVAILABLE", "sanctions list has not been synced yet", "", tierFromHeader(r)))
		return
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, errorEnvelope("INTERNAL", "sanctions screening failed", "", tierFromHeader(r)))
		return
	}

	writeJSON(w, http.StatusOK, Envelope[service.ScreeningResponse]{
		Success: true,
		Data:    response,
		Meta:    newMeta("", tierFromHeader(r), freshness("sanctions_list", 0)),
	})
}
