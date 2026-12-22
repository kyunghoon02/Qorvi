package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/qorvi/qorvi/apps/api/internal/service"
	"github.com/qorvi/qorvi/packages/domain"
)

type testSanctionsScreeningRepository struct {
	rows    []domain.SanctionedAddress
	findErr error
}

func (r *testSanctionsScreeningRepository) FindSanctionedAddresses(_ context.Context, addresses []string) ([]domain.SanctionedAddress, error) {
	if r.findErr != nil {
		return nil, r.findErr
	}
	found := make([]domain.SanctionedAddress, 0)
	for _, address := range addresses {
		for _, row := range r.rows {
			if row.Address == address {
				found = append(found, row)
			}
		}
	}
	return found, nil
}

func (r *testSanctionsScreeningRepository) ReadSanctionsListState(context.Context, string) (domain.SanctionsListState, error) {
	return domain.SanctionsListState{
		ListSource:      domain.SanctionsListOFACSDN,
		PublishedOn:     time.Date(2026, time.December, 18, 0, 0, 0, 0, time.UTC),
		LastSyncedAt:    time.Now().UTC().Add(-time.Hour),
		ActiveAddresses: 1,
	}, nil
}

const testScreeningListedAddress = "0x00000000000000000000000000000000000000aa"

func newScreeningTestServer(repo *testSanctionsScreeningRepository) *Server {
	return NewWithDependencies(Dependencies{
		Screening: service.NewSanctionsScreeningService(repo),
	})
}

func testScreeningRepository() *testSanctionsScreeningRepository {
	return &testSanctionsScreeningRepository{rows: []domain.SanctionedAddress{{
		ListSource:    domain.SanctionsListOFACSDN,
		EntityUID:     "100",
		EntityName:    "Example Party",
		EntityType:    "entity",
		Programs:      []string{"CYBER2"},
		AssetSymbol:   "ETH",
		Address:       testScreeningListedAddress,
		AddressRaw:    testScreeningListedAddress,
		AddressFamily: domain.AddressFamilyEVM,
		FirstSeenAt:   time.Date(2026, time.December, 1, 6, 0, 0, 0, time.UTC),
	}}}
}

func TestScreenAddressRoute(t *testing.T) {
	t.Parallel()

	srv := newScreeningTestServer(testScreeningRepository())

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/screening/addresses/0x00000000000000000000000000000000000000AA", nil)
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var body Envelope[service.ScreeningResponse]
	decode(t, rr.Body.Bytes(), &body)

	if !body.Success || len(body.Data.Results) != 1 {
		t.Fatalf("unexpected body %+v", body)
	}
	result := body.Data.Results[0]
	if result.Status != service.ScreeningStatusListed || result.NormalizedAddress != testScreeningListedAddress {
		t.Fatalf("unexpected result %+v", result)
	}
	if len(result.Matches) != 1 || result.Matches[0].EntityName != "Example Party" {
		t.Fatalf("unexpected matches %+v", result.Matches)
	}
	if body.Data.List.PublishedOn != "2026-12-18" || body.Data.List.Stale {
		t.Fatalf("unexpected list info %+v", body.Data.List)
	}
	if body.Meta.Freshness.Source != "sanctions_list" {
		t.Fatalf("unexpected freshness source %q", body.Meta.Freshness.Source)
	}
}

func TestScreenAddressesBatchRoute(t *testing.T) {
	t.Parallel()

	srv := newScreeningTestServer(testScreeningRepository())

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/screening/addresses", strings.NewReader(
		`{"addresses":["0x00000000000000000000000000000000000000cc","0x00000000000000000000000000000000000000aa"]}`,
	))
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d: %s", rr.Code, rr.Body.String())
	}
	var body Envelope[service.ScreeningResponse]
	decode(t, rr.Body.Bytes(), &body)

	if len(body.Data.Results) != 2 ||
		body.Data.Results[0].Status != service.ScreeningStatusNotListed ||
		body.Data.Results[1].Status != service.ScreeningStatusListed {
		t.Fatalf("unexpected results %+v", body.Data.Results)
	}
	if !strings.Contains(rr.Body.String(), `"matches":[]`) {
		t.Fatalf("an unlisted address must serialise matches as an empty array: %s", rr.Body.String())
	}
}

func TestScreeningRoutesRejectInvalidRequests(t *testing.T) {
	t.Parallel()

	tooMany := make([]string, 0, service.MaxScreeningBatchSize+1)
	for index := range service.MaxScreeningBatchSize + 1 {
		tooMany = append(tooMany, fmt.Sprintf(`"0x%040x"`, index+1))
	}

	tests := []struct {
		name        string
		method      string
		target      string
		body        string
		wantMessage string
	}{
		{
			name:        "malformed 0x address in the path",
			method:      http.MethodGet,
			target:      "/v1/screening/addresses/0x1234",
			wantMessage: "address 1 starts with 0x but is not a 20-byte hex address",
		},
		{
			name:        "body is not JSON",
			method:      http.MethodPost,
			target:      "/v1/screening/addresses",
			body:        "addresses=0x00",
			wantMessage: "request body must be JSON with an addresses array",
		},
		{
			name:        "empty address list",
			method:      http.MethodPost,
			target:      "/v1/screening/addresses",
			body:        `{"addresses":[]}`,
			wantMessage: "at least one address is required",
		},
		{
			name:        "too many addresses",
			method:      http.MethodPost,
			target:      "/v1/screening/addresses",
			body:        `{"addresses":[` + strings.Join(tooMany, ",") + `]}`,
			wantMessage: "at most 100 addresses per request",
		},
		{
			name:        "body over the size limit",
			method:      http.MethodPost,
			target:      "/v1/screening/addresses",
			body:        `{"addresses":["` + strings.Repeat("a", screeningRequestBodyLimit) + `"]}`,
			wantMessage: "request body must be JSON with an addresses array",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			srv := newScreeningTestServer(testScreeningRepository())
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(test.method, test.target, strings.NewReader(test.body))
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

func TestScreeningRouteIsUnavailableWithoutAStoredList(t *testing.T) {
	t.Parallel()

	// New() wires no storage, which is how the API starts without a database.
	srv := New()

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/screening/addresses/"+testScreeningListedAddress, nil)
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected status 503, got %d: %s", rr.Code, rr.Body.String())
	}
	var body Envelope[any]
	decode(t, rr.Body.Bytes(), &body)
	if body.Success || body.Error == nil || body.Error.Code != "UNAVAILABLE" {
		t.Fatalf("unexpected error body %+v", body.Error)
	}
}

func TestScreeningRouteHidesStorageErrors(t *testing.T) {
	t.Parallel()

	srv := newScreeningTestServer(&testSanctionsScreeningRepository{findErr: errors.New("dial tcp 10.0.0.5:5432: connection refused")})

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/screening/addresses/"+testScreeningListedAddress, nil)
	srv.Handler().ServeHTTP(rr, req)

	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("expected status 500, got %d", rr.Code)
	}
	if strings.Contains(rr.Body.String(), "10.0.0.5") {
		t.Fatalf("the response must not leak storage details: %s", rr.Body.String())
	}
}

func BenchmarkScreenAddressRoute(b *testing.B) {
	srv := newScreeningTestServer(testScreeningRepository())
	handler := srv.Handler()

	b.ReportAllocs()
	for b.Loop() {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/screening/addresses/"+testScreeningListedAddress, nil)
		handler.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			b.Fatalf("unexpected status %d", rr.Code)
		}
	}
}
