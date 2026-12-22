package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/qorvi/qorvi/apps/api/internal/repository"
	"github.com/qorvi/qorvi/apps/api/internal/service"
	"github.com/qorvi/qorvi/packages/domain"
)

// testExposureGraph serves a fixed set of transfers: every transfer that
// touches a frontier address in the direction asked for.
type testExposureGraph struct {
	transfers []domain.Transfer
	err       error
}

func (g *testExposureGraph) ReadExposureTransfers(
	_ context.Context,
	_ domain.Chain,
	direction domain.ExposureDirection,
	frontier []domain.ExposureFrontierEntry,
	_ int,
) ([]domain.Transfer, error) {
	if g.err != nil {
		return nil, g.err
	}
	found := make([]domain.Transfer, 0)
	for _, entry := range frontier {
		for _, transfer := range g.transfers {
			near := transfer.To
			if direction == domain.ExposureDirectionOutbound {
				near = transfer.From
			}
			if near == entry.Address {
				found = append(found, transfer)
			}
		}
	}
	return found, nil
}

func (g *testExposureGraph) ReadAddressEntityTypes(context.Context, domain.Chain, []string) (map[string][]string, error) {
	return map[string][]string{}, nil
}

const (
	testExposureSubject = "0x00000000000000000000000000000000000000f1"
	testExposureHop     = "0x000000000000000000000000000000000000000a"
)

func newExposureTestServer(graph repository.ExposureGraphRepository) *Server {
	screening := service.NewSanctionsScreeningService(testScreeningRepository())
	return NewWithDependencies(Dependencies{
		Screening: screening,
		Exposure:  service.NewExposureService(graph, screening),
	})
}

func testExposureTransfers() []domain.Transfer {
	at := func(day int) time.Time { return time.Date(2026, time.March, day, 8, 30, 0, 0, time.UTC) }
	return []domain.Transfer{
		{From: testScreeningListedAddress, To: testExposureHop, TxHash: "0xfeed01", ObservedAt: at(2), Amount: "1200", TokenSymbol: "USDT"},
		{From: testExposureHop, To: testExposureSubject, TxHash: "0xfeed02", ObservedAt: at(4), Amount: "1150", TokenSymbol: "USDT"},
	}
}

func TestTraceExposureRoute(t *testing.T) {
	t.Parallel()

	srv := newExposureTestServer(&testExposureGraph{transfers: testExposureTransfers()})

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/exposure/addresses/0x00000000000000000000000000000000000000F1?maxHops=2", nil)
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var body Envelope[service.ExposureResponse]
	decode(t, rr.Body.Bytes(), &body)

	data := body.Data
	if !body.Success || data.Status != service.ExposureStatusExposed || data.NormalizedAddress != testExposureSubject {
		t.Fatalf("unexpected body %+v", data)
	}
	if data.Direct.Status != service.ScreeningStatusNotListed {
		t.Fatalf("direct status = %q, want not listed", data.Direct.Status)
	}
	if data.Limits.MaxHops != 2 {
		t.Fatalf("limits = %+v, want maxHops 2", data.Limits)
	}
	if len(data.Findings) != 1 {
		t.Fatalf("findings = %+v, want 1", data.Findings)
	}
	finding := data.Findings[0]
	if finding.Direction != "inbound" || finding.Hops != 2 || finding.SanctionedAddress != testScreeningListedAddress || finding.Status != "listed" {
		t.Fatalf("unexpected finding %+v", finding)
	}
	if len(finding.Path) != 2 || finding.Path[0].TxHash != "0xfeed01" || finding.Path[1].To != testExposureSubject ||
		finding.Path[1].ObservedAt != "2026-03-04T08:30:00Z" {
		t.Fatalf("unexpected path %+v", finding.Path)
	}
	if len(finding.Matches) != 1 || finding.Matches[0].EntityName != "Example Party" {
		t.Fatalf("unexpected matches %+v", finding.Matches)
	}
	if len(data.Coverage) != 2 || data.Coverage[0].Direction != "inbound" || data.Coverage[1].Direction != "outbound" {
		t.Fatalf("unexpected coverage %+v", data.Coverage)
	}
	if data.List.PublishedOn != "2026-12-18" {
		t.Fatalf("unexpected list info %+v", data.List)
	}
	if body.Meta.Freshness.Source != "sanctions_list" {
		t.Fatalf("unexpected freshness source %q", body.Meta.Freshness.Source)
	}
}

func TestTraceExposureRouteSerialisesAnEmptyResultAsLists(t *testing.T) {
	t.Parallel()

	srv := newExposureTestServer(&testExposureGraph{})

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/exposure/addresses/"+testExposureSubject+"?direction=inbound", nil)
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rr.Code, rr.Body.String())
	}
	raw := rr.Body.String()
	for _, want := range []string{
		`"status":"none_found"`,
		`"findings":[]`,
		`"stoppedAtServices":[]`,
		`"skippedHighActivity":[]`,
		`"truncationReasons":[]`,
		`"truncated":false`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("response is missing %s: %s", want, raw)
		}
	}
	var body Envelope[service.ExposureResponse]
	decode(t, rr.Body.Bytes(), &body)
	if len(body.Data.Coverage) != 1 || body.Data.Coverage[0].Direction != "inbound" {
		t.Fatalf("coverage = %+v, want only the inbound direction", body.Data.Coverage)
	}
}

func TestTraceExposureRouteRejectsInvalidRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		target      string
		wantMessage string
	}{
		{
			name:        "malformed address",
			target:      "/v1/exposure/addresses/0x1234",
			wantMessage: "address 1 starts with 0x but is not a 20-byte hex address",
		},
		{
			name:        "address of another chain",
			target:      "/v1/exposure/addresses/bc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh",
			wantMessage: "exposure tracing supports EVM addresses only",
		},
		{
			name:        "maxHops is not a number",
			target:      "/v1/exposure/addresses/" + testExposureSubject + "?maxHops=many",
			wantMessage: "maxHops must be a whole number of 1 or more",
		},
		{
			name:        "maxHops is zero",
			target:      "/v1/exposure/addresses/" + testExposureSubject + "?maxHops=0",
			wantMessage: "maxHops must be a whole number of 1 or more",
		},
		{
			name:        "maxHops over the cap",
			target:      "/v1/exposure/addresses/" + testExposureSubject + "?maxHops=9",
			wantMessage: "maxHops must be between 1 and 5",
		},
		{
			name:        "unknown direction",
			target:      "/v1/exposure/addresses/" + testExposureSubject + "?direction=sideways",
			wantMessage: "direction must be inbound, outbound or both",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			srv := newExposureTestServer(&testExposureGraph{})
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, test.target, nil)
			srv.Handler().ServeHTTP(rr, req)

			if rr.Code != http.StatusBadRequest {
				t.Fatalf("expected status 400, got %d: %s", rr.Code, rr.Body.String())
			}
			var body Envelope[any]
			decode(t, rr.Body.Bytes(), &body)
			if body.Success || body.Error == nil || body.Error.Code != "INVALID_ARGUMENT" || body.Error.Message != test.wantMessage {
				t.Fatalf("unexpected error body %+v", body.Error)
			}
		})
	}
}

func TestTraceExposureRouteIsUnavailableWithoutData(t *testing.T) {
	t.Parallel()

	t.Run("no sanctions list", func(t *testing.T) {
		t.Parallel()

		// New() wires no storage, which is how the API starts without a database.
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/exposure/addresses/"+testExposureSubject, nil)
		New().Handler().ServeHTTP(rr, req)

		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected status 503, got %d: %s", rr.Code, rr.Body.String())
		}
		var body Envelope[any]
		decode(t, rr.Body.Bytes(), &body)
		if body.Error == nil || body.Error.Message != "sanctions list has not been synced yet" {
			t.Fatalf("unexpected error body %+v", body.Error)
		}
	})

	t.Run("a list but no transfer data", func(t *testing.T) {
		t.Parallel()

		// Only screening is wired; the exposure service falls back to a graph
		// repository without a reader.
		srv := NewWithDependencies(Dependencies{
			Screening: service.NewSanctionsScreeningService(testScreeningRepository()),
		})
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/exposure/addresses/"+testExposureSubject, nil)
		srv.Handler().ServeHTTP(rr, req)

		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("expected status 503, got %d: %s", rr.Code, rr.Body.String())
		}
		var body Envelope[any]
		decode(t, rr.Body.Bytes(), &body)
		if body.Error == nil || body.Error.Code != "UNAVAILABLE" || body.Error.Message != "transfer data is not available" {
			t.Fatalf("unexpected error body %+v", body.Error)
		}
	})
}

func TestTraceExposureRouteHidesStorageErrors(t *testing.T) {
	t.Parallel()

	srv := newExposureTestServer(&testExposureGraph{err: errors.New("dial tcp 10.0.0.5:5432: connection refused")})

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/exposure/addresses/"+testExposureSubject, nil)
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected status 500, got %d", rr.Code)
	}
	if strings.Contains(rr.Body.String(), "10.0.0.5") {
		t.Fatalf("the response must not leak storage details: %s", rr.Body.String())
	}
}
