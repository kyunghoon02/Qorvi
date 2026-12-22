package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/qorvi/qorvi/apps/api/internal/service"
)

func TestAssessSanctionsRiskRoute(t *testing.T) {
	t.Parallel()

	srv := newExposureTestServer(&testExposureGraph{transfers: testExposureTransfers()})

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/risk/addresses/"+testExposureSubject+"?maxHops=2", nil)
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var body Envelope[service.RiskResponse]
	decode(t, rr.Body.Bytes(), &body)

	data := body.Data
	if !body.Success || data.Level != "medium" || data.NormalizedAddress != testExposureSubject || data.Incomplete {
		t.Fatalf("unexpected body %+v", data)
	}
	if len(data.Reasons) != 1 {
		t.Fatalf("reasons = %+v, want 1", data.Reasons)
	}
	reason := data.Reasons[0]
	if reason.Rule != "two_hops_from_listed" || reason.Level != "medium" || reason.Side != "inbound" || reason.Hops != 2 ||
		reason.SanctionedAddress != testScreeningListedAddress || reason.Status != "listed" {
		t.Fatalf("unexpected reason %+v", reason)
	}
	if len(reason.Path) != 2 || reason.Path[0].TxHash != "0xfeed01" || len(reason.Matches) != 1 {
		t.Fatalf("unexpected evidence %+v", reason)
	}
	if data.Limits.MaxHops != 2 || len(data.Coverage) != 2 {
		t.Fatalf("limits = %+v coverage = %+v", data.Limits, data.Coverage)
	}
	// 1200 went in at the far end and 1150 came on: no more than 1150.
	if want := `"maxAmount":{"amount":"1150","tokenSymbol":"USDT"}`; !strings.Contains(rr.Body.String(), want) {
		t.Fatalf("response is missing %s: %s", want, rr.Body.String())
	}
	if body.Meta.Freshness.Source != "sanctions_list" {
		t.Fatalf("unexpected freshness source %q", body.Meta.Freshness.Source)
	}
}

func TestAssessSanctionsRiskRouteForAListedAddress(t *testing.T) {
	t.Parallel()

	srv := newExposureTestServer(&testExposureGraph{})

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/risk/addresses/"+testScreeningListedAddress, nil)
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rr.Code, rr.Body.String())
	}
	raw := rr.Body.String()
	for _, want := range []string{`"level":"critical"`, `"rule":"listed"`, `"side":"self"`, `"path":[]`, `"incomplete":false`} {
		if !strings.Contains(raw, want) {
			t.Errorf("response is missing %s: %s", want, raw)
		}
	}
	if strings.Contains(raw, "maxAmount") {
		t.Errorf("a reason about the address itself has no amount: %s", raw)
	}
}

func TestAssessSanctionsRiskRouteSerialisesNoRiskAsLists(t *testing.T) {
	t.Parallel()

	srv := newExposureTestServer(&testExposureGraph{})

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/risk/addresses/"+testExposureSubject+"?direction=outbound", nil)
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rr.Code, rr.Body.String())
	}
	raw := rr.Body.String()
	for _, want := range []string{`"level":"none"`, `"reasons":[]`, `"direction":"outbound"`} {
		if !strings.Contains(raw, want) {
			t.Errorf("response is missing %s: %s", want, raw)
		}
	}
}

func TestAssessSanctionsRiskRouteErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		srv         *Server
		target      string
		wantStatus  int
		wantCode    string
		wantMessage string
	}{
		{
			name:        "malformed address",
			srv:         newExposureTestServer(&testExposureGraph{}),
			target:      "/v1/risk/addresses/0x1234",
			wantStatus:  http.StatusBadRequest,
			wantCode:    "INVALID_ARGUMENT",
			wantMessage: "address 1 starts with 0x but is not a 20-byte hex address",
		},
		{
			name:        "maxHops over the cap",
			srv:         newExposureTestServer(&testExposureGraph{}),
			target:      "/v1/risk/addresses/" + testExposureSubject + "?maxHops=9",
			wantStatus:  http.StatusBadRequest,
			wantCode:    "INVALID_ARGUMENT",
			wantMessage: "maxHops must be between 1 and 5",
		},
		{
			name:        "maxHops is not a number",
			srv:         newExposureTestServer(&testExposureGraph{}),
			target:      "/v1/risk/addresses/" + testExposureSubject + "?maxHops=x",
			wantStatus:  http.StatusBadRequest,
			wantCode:    "INVALID_ARGUMENT",
			wantMessage: "maxHops must be a whole number of 1 or more",
		},
		{
			name:        "no sanctions list",
			srv:         New(),
			target:      "/v1/risk/addresses/" + testExposureSubject,
			wantStatus:  http.StatusServiceUnavailable,
			wantCode:    "UNAVAILABLE",
			wantMessage: "sanctions list has not been synced yet",
		},
		{
			name: "a list but no transfer data",
			srv: NewWithDependencies(Dependencies{
				Screening: service.NewSanctionsScreeningService(testScreeningRepository()),
			}),
			target:      "/v1/risk/addresses/" + testExposureSubject,
			wantStatus:  http.StatusServiceUnavailable,
			wantCode:    "UNAVAILABLE",
			wantMessage: "transfer data is not available",
		},
		{
			name:        "storage error",
			srv:         newExposureTestServer(&testExposureGraph{err: errors.New("dial tcp 10.0.0.5:5432: connection refused")}),
			target:      "/v1/risk/addresses/" + testExposureSubject,
			wantStatus:  http.StatusInternalServerError,
			wantCode:    "INTERNAL",
			wantMessage: "risk assessment failed",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, test.target, nil)
			test.srv.Handler().ServeHTTP(rr, req)

			if rr.Code != test.wantStatus {
				t.Fatalf("expected status %d, got %d: %s", test.wantStatus, rr.Code, rr.Body.String())
			}
			var body Envelope[any]
			decode(t, rr.Body.Bytes(), &body)
			if body.Success || body.Error == nil || body.Error.Code != test.wantCode || body.Error.Message != test.wantMessage {
				t.Fatalf("unexpected error body %+v", body.Error)
			}
			if strings.Contains(rr.Body.String(), "10.0.0.5") {
				t.Fatalf("the response must not leak storage details: %s", rr.Body.String())
			}
		})
	}
}
