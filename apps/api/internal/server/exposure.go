package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/qorvi/qorvi/apps/api/internal/service"
)

func (s *Server) handleTraceExposure(w http.ResponseWriter, r *http.Request) {
	request, ok := parseExposureRequest(w, r)
	if !ok {
		return
	}
	response, err := s.exposure.TraceAddress(r.Context(), request)
	if writeExposureError(w, r, err, "exposure trace failed") {
		return
	}

	writeJSON(w, http.StatusOK, Envelope[service.ExposureResponse]{
		Success: true,
		Data:    response,
		Meta:    newMeta("", tierFromHeader(r), freshness("sanctions_list", 0)),
	})
}

func (s *Server) handleAssessSanctionsRisk(w http.ResponseWriter, r *http.Request) {
	request, ok := parseExposureRequest(w, r)
	if !ok {
		return
	}
	response, err := s.risk.AssessAddress(r.Context(), request)
	if writeExposureError(w, r, err, "risk assessment failed") {
		return
	}

	writeJSON(w, http.StatusOK, Envelope[service.RiskResponse]{
		Success: true,
		Data:    response,
		Meta:    newMeta("", tierFromHeader(r), freshness("sanctions_list", 0)),
	})
}

// parseExposureRequest reads the address from the path and the optional
// maxHops and direction from the query. It writes the 400 itself and returns
// false when maxHops is not a number.
func parseExposureRequest(w http.ResponseWriter, r *http.Request) (service.ExposureRequest, bool) {
	request := service.ExposureRequest{
		Address:   r.PathValue("address"),
		Direction: r.URL.Query().Get("direction"),
	}
	if raw := strings.TrimSpace(r.URL.Query().Get("maxHops")); raw != "" {
		maxHops, err := strconv.Atoi(raw)
		if err != nil || maxHops == 0 {
			writeJSON(w, http.StatusBadRequest, errorEnvelope("INVALID_ARGUMENT", "maxHops must be a whole number of 1 or more", "", tierFromHeader(r)))
			return service.ExposureRequest{}, false
		}
		request.MaxHops = maxHops
	}
	return request, true
}

// writeExposureError writes the response for a failed trace and reports
// whether there was an error.
func writeExposureError(w http.ResponseWriter, r *http.Request, err error, internalMessage string) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, service.ErrScreeningInvalidRequest):
		message := strings.TrimPrefix(err.Error(), service.ErrScreeningInvalidRequest.Error()+": ")
		writeJSON(w, http.StatusBadRequest, errorEnvelope("INVALID_ARGUMENT", message, "", tierFromHeader(r)))
	case errors.Is(err, service.ErrScreeningUnavailable):
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("UNAVAILABLE", "sanctions list has not been synced yet", "", tierFromHeader(r)))
	case errors.Is(err, service.ErrExposureUnavailable):
		// 503, not an empty 200: without transfer data "none found" would be
		// an answer nobody looked for.
		writeJSON(w, http.StatusServiceUnavailable, errorEnvelope("UNAVAILABLE", "transfer data is not available", "", tierFromHeader(r)))
	default:
		writeJSON(w, http.StatusInternalServerError, errorEnvelope("INTERNAL", internalMessage, "", tierFromHeader(r)))
	}
	return true
}
