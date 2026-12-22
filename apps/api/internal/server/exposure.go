package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/qorvi/qorvi/apps/api/internal/service"
)

func (s *Server) handleTraceExposure(w http.ResponseWriter, r *http.Request) {
	request := service.ExposureRequest{
		Address:   r.PathValue("address"),
		Direction: r.URL.Query().Get("direction"),
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("maxHops")); raw != "" {
		maxHops, err := strconv.Atoi(raw)
		if err != nil || maxHops == 0 {
			writeJSON(w, http.StatusBadRequest, errorEnvelope("INVALID_ARGUMENT", "maxHops must be a whole number of 1 or more", "", tierFromHeader(r)))
			return
		}
		request.MaxHops = maxHops
	}

	response, err := s.exposure.TraceAddress(r.Context(), request)
	switch {
	case errors.Is(err, service.ErrScreeningInvalidRequest):
		message := strings.TrimPrefix(err.Error(), service.ErrScreeningInvalidRequest.Error()+": ")
		writeJSON(w, http.StatusBadRequest, errorEnvelope("INVALID_ARGUMENT", message, "", tierFromHeader(r)))
		return
	case errors.Is(err, service.ErrScreeningUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("UNAVAILABLE", "sanctions list has not been synced yet", "", tierFromHeader(r)))
		return
	case errors.Is(err, service.ErrExposureUnavailable):
		// 503, not an empty 200: without transfer data "none found" would be
		// an answer nobody looked for.
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("UNAVAILABLE", "transfer data is not available", "", tierFromHeader(r)))
		return
	case err != nil:
		writeJSON(w, http.StatusInternalServerError, errorEnvelope("INTERNAL", "exposure trace failed", "", tierFromHeader(r)))
		return
	}

	writeJSON(w, http.StatusOK, Envelope[service.ExposureResponse]{
		Success: true,
		Data:    response,
		Meta:    newMeta("", tierFromHeader(r), freshness("sanctions_list", 0)),
	})
}
