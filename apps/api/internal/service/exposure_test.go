package service

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/qorvi/qorvi/apps/api/internal/repository"
	"github.com/qorvi/qorvi/packages/db"
	"github.com/qorvi/qorvi/packages/domain"
)

type fakeExposureRead struct {
	direction domain.ExposureDirection
	frontier  []domain.ExposureFrontierEntry
	limit     int
}

// fakeExposureGraph answers like the PostgreSQL store: per frontier address,
// the transfers within the bound, nearest in time first, cut at the limit.
type fakeExposureGraph struct {
	transfers    []domain.Transfer
	entityTypes  map[string][]string
	transfersErr error
	entityErr    error
	reads        []fakeExposureRead
}

func (f *fakeExposureGraph) ReadExposureTransfers(
	_ context.Context,
	chain domain.Chain,
	direction domain.ExposureDirection,
	frontier []domain.ExposureFrontierEntry,
	limit int,
) ([]domain.Transfer, error) {
	f.reads = append(f.reads, fakeExposureRead{direction: direction, frontier: append([]domain.ExposureFrontierEntry{}, frontier...), limit: limit})
	if f.transfersErr != nil {
		return nil, f.transfersErr
	}
	if chain != domain.ChainEVM {
		return nil, fmt.Errorf("unexpected chain %q", chain)
	}

	found := make([]domain.Transfer, 0)
	for _, entry := range frontier {
		matching := make([]domain.Transfer, 0)
		for _, transfer := range f.transfers {
			near := transfer.To
			if direction == domain.ExposureDirectionOutbound {
				near = transfer.From
			}
			if near != entry.Address {
				continue
			}
			if !entry.Bound.IsZero() {
				if direction == domain.ExposureDirectionInbound && transfer.ObservedAt.After(entry.Bound) {
					continue
				}
				if direction == domain.ExposureDirectionOutbound && transfer.ObservedAt.Before(entry.Bound) {
					continue
				}
			}
			matching = append(matching, transfer)
		}
		sort.SliceStable(matching, func(i, j int) bool {
			if direction == domain.ExposureDirectionOutbound {
				return matching[i].ObservedAt.Before(matching[j].ObservedAt)
			}
			return matching[i].ObservedAt.After(matching[j].ObservedAt)
		})
		if len(matching) > limit {
			matching = matching[:limit]
		}
		found = append(found, matching...)
	}
	return found, nil
}

func (f *fakeExposureGraph) ReadAddressEntityTypes(_ context.Context, _ domain.Chain, addresses []string) (map[string][]string, error) {
	if f.entityErr != nil {
		return nil, f.entityErr
	}
	found := map[string][]string{}
	for _, address := range addresses {
		if entityTypes, ok := f.entityTypes[address]; ok {
			found[address] = entityTypes
		}
	}
	return found, nil
}

const (
	exposureSubject = "0x00000000000000000000000000000000000000f1"
	exposureHopA    = "0x000000000000000000000000000000000000000a"
	exposureHopB    = "0x000000000000000000000000000000000000000b"
	exposureService = "0x00000000000000000000000000000000000000e1"
)

func exposureDay(n int) time.Time {
	return time.Date(2026, time.January, 1, 9, 0, 0, 0, time.UTC).AddDate(0, 0, n-1)
}

func exposureTransfer(from string, to string, dayOfYear int) domain.Transfer {
	return domain.Transfer{
		From:         from,
		To:           to,
		TxHash:       fmt.Sprintf("0xhash%02d%s", dayOfYear, from[len(from)-2:]),
		ObservedAt:   exposureDay(dayOfYear),
		Amount:       "2500",
		TokenSymbol:  "USDT",
		TokenAddress: "0xdac17f958d2ee523a2206206994597c13d831ec7",
	}
}

func newExposureTestService(graph *fakeExposureGraph, sanctions *fakeSanctionsScreeningRepository) *ExposureService {
	return NewExposureService(graph, newScreeningTestService(sanctions))
}

func TestExposureServiceReportsPathsInBothDirections(t *testing.T) {
	t.Parallel()

	graph := &fakeExposureGraph{transfers: []domain.Transfer{
		// Source of funds: listed address -> a -> subject.
		exposureTransfer(screeningListedAddress, exposureHopA, 3),
		exposureTransfer(exposureHopA, exposureSubject, 5),
		// Destination of funds: subject -> b -> delisted address.
		exposureTransfer(exposureSubject, exposureHopB, 7),
		exposureTransfer(exposureHopB, screeningDelistedAddress, 9),
	}}
	sanctions := newScreeningTestRepository()

	response, err := newExposureTestService(graph, sanctions).TraceAddress(context.Background(), ExposureRequest{
		Address: "0x00000000000000000000000000000000000000F1",
	})
	if err != nil {
		t.Fatalf("trace: %v", err)
	}

	if response.Status != ExposureStatusExposed {
		t.Fatalf("status = %q, want %q", response.Status, ExposureStatusExposed)
	}
	if response.Address != "0x00000000000000000000000000000000000000F1" || response.NormalizedAddress != exposureSubject || response.Chain != "evm" {
		t.Fatalf("address fields = %q %q %q", response.Address, response.NormalizedAddress, response.Chain)
	}
	if response.Direct.Status != ScreeningStatusNotListed || len(response.Direct.Matches) != 0 {
		t.Fatalf("direct = %+v, want not listed", response.Direct)
	}
	if response.List.PublishedOn != "2026-12-18" || response.List.Stale {
		t.Fatalf("list = %+v", response.List)
	}
	if want := (ExposureLimits{MaxHops: 3, MaxTransfersPerAddress: 100, MaxAddresses: 300}); response.Limits != want {
		t.Fatalf("limits = %+v, want %+v", response.Limits, want)
	}
	if len(response.Findings) != 2 {
		t.Fatalf("findings = %d, want 2: %+v", len(response.Findings), response.Findings)
	}

	inbound := response.Findings[0]
	if inbound.Direction != "inbound" || inbound.Hops != 2 || inbound.Status != ScreeningStatusListed || inbound.SanctionedAddress != screeningListedAddress {
		t.Fatalf("inbound finding = %+v", inbound)
	}
	wantPath := []ExposureTransfer{
		{From: screeningListedAddress, To: exposureHopA, TxHash: "0xhash03aa", ObservedAt: "2026-01-03T09:00:00Z", Amount: "2500", TokenSymbol: "USDT", TokenAddress: "0xdac17f958d2ee523a2206206994597c13d831ec7"},
		{From: exposureHopA, To: exposureSubject, TxHash: "0xhash050a", ObservedAt: "2026-01-05T09:00:00Z", Amount: "2500", TokenSymbol: "USDT", TokenAddress: "0xdac17f958d2ee523a2206206994597c13d831ec7"},
	}
	if !reflect.DeepEqual(inbound.Path, wantPath) {
		t.Fatalf("inbound path = %+v, want %+v", inbound.Path, wantPath)
	}
	if len(inbound.Matches) != 1 || inbound.Matches[0].EntityName != "Example Party 100" || !inbound.Matches[0].Active {
		t.Fatalf("inbound matches = %+v", inbound.Matches)
	}
	// Listed in 2022, transferred in 2026.
	if inbound.AfterListing == nil || !*inbound.AfterListing {
		t.Fatalf("inbound afterListing = %v, want true", inbound.AfterListing)
	}
	wantAmount := ExposureAmount{Amount: "2500", TokenSymbol: "USDT", TokenAddress: "0xdac17f958d2ee523a2206206994597c13d831ec7"}
	if inbound.MaxAmount == nil || *inbound.MaxAmount != wantAmount {
		t.Fatalf("inbound maxAmount = %+v, want %+v", inbound.MaxAmount, wantAmount)
	}

	outbound := response.Findings[1]
	if outbound.Direction != "outbound" || outbound.Hops != 2 || outbound.Status != ScreeningStatusDelisted || outbound.SanctionedAddress != screeningDelistedAddress {
		t.Fatalf("outbound finding = %+v", outbound)
	}
	if outbound.Path[0].From != exposureSubject || outbound.Path[1].To != screeningDelistedAddress {
		t.Fatalf("outbound path = %+v, want subject first and the delisted address last", outbound.Path)
	}
	if outbound.MaxAmount == nil || *outbound.MaxAmount != wantAmount {
		t.Fatalf("outbound maxAmount = %+v, want %+v", outbound.MaxAmount, wantAmount)
	}

	if len(response.Coverage) != 2 || response.Coverage[0].Direction != "inbound" || response.Coverage[1].Direction != "outbound" {
		t.Fatalf("coverage = %+v", response.Coverage)
	}
	for _, coverage := range response.Coverage {
		if coverage.AddressesVisited != 1 || coverage.TransfersExamined != 2 || coverage.Truncated {
			t.Fatalf("%s coverage = %+v", coverage.Direction, coverage)
		}
	}
}

func TestExposureServiceMaxAmount(t *testing.T) {
	t.Parallel()

	eth := func(from string, to string, dayOfYear int, amount string) domain.Transfer {
		transfer := exposureTransfer(from, to, dayOfYear)
		transfer.Amount, transfer.TokenSymbol, transfer.TokenAddress = amount, "ETH", ""
		return transfer
	}
	trace := func(t *testing.T, limits domain.ExposureLimits, transfers ...domain.Transfer) ExposureFinding {
		t.Helper()
		service := newExposureTestService(&fakeExposureGraph{transfers: transfers}, newScreeningTestRepository())
		if limits != (domain.ExposureLimits{}) {
			service.Limits = limits
		}
		response, err := service.TraceAddress(context.Background(), ExposureRequest{Address: exposureSubject, Direction: "inbound"})
		if err != nil {
			t.Fatalf("trace: %v", err)
		}
		if len(response.Findings) != 1 {
			t.Fatalf("findings = %+v, want 1", response.Findings)
		}
		return response.Findings[0]
	}

	t.Run("every route counts, not only the path shown", func(t *testing.T) {
		finding := trace(t, domain.ExposureLimits{},
			eth(screeningListedAddress, exposureSubject, 9, "0.1"),
			eth(screeningListedAddress, exposureHopA, 3, "50"),
			eth(exposureHopA, exposureSubject, 5, "30"),
		)
		if finding.Hops != 1 || len(finding.Path) != 1 || finding.Path[0].Amount != "0.1" {
			t.Fatalf("finding = %+v, want the direct transfer as the path", finding)
		}
		if want := (ExposureAmount{Amount: "30.1", TokenSymbol: "ETH"}); finding.MaxAmount == nil || *finding.MaxAmount != want {
			t.Fatalf("maxAmount = %+v, want %+v", finding.MaxAmount, want)
		}
	})

	t.Run("two tokens on the way: no amount", func(t *testing.T) {
		finding := trace(t, domain.ExposureLimits{},
			exposureTransfer(screeningListedAddress, exposureHopA, 3),
			eth(exposureHopA, exposureSubject, 5, "1"),
		)
		if finding.MaxAmount != nil {
			t.Fatalf("maxAmount = %+v, want none", finding.MaxAmount)
		}
	})

	t.Run("a trace cut short: no amount", func(t *testing.T) {
		finding := trace(t, domain.ExposureLimits{MaxHops: 3, MaxTransfersPerAddress: 2, MaxAddresses: 300},
			eth(screeningListedAddress, exposureSubject, 9, "0.1"),
			eth(exposureHopA, exposureSubject, 8, "1"),
			eth(exposureHopB, exposureSubject, 7, "1"),
		)
		if finding.MaxAmount != nil {
			t.Fatalf("maxAmount = %+v, want none", finding.MaxAmount)
		}
	})
}

func TestExposureServiceStatus(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		transfers  []domain.Transfer
		wantStatus string
		wantCount  int
	}{
		{
			name:       "no transfers at all",
			wantStatus: ExposureStatusNoneFound,
		},
		{
			name:       "transfers that lead nowhere",
			transfers:  []domain.Transfer{exposureTransfer(exposureHopA, exposureSubject, 5)},
			wantStatus: ExposureStatusNoneFound,
		},
		{
			name:       "only a delisted address",
			transfers:  []domain.Transfer{exposureTransfer(screeningDelistedAddress, exposureSubject, 5)},
			wantStatus: ExposureStatusExposedToDelisted,
			wantCount:  1,
		},
		{
			name: "a listed address outweighs a delisted one",
			transfers: []domain.Transfer{
				exposureTransfer(screeningDelistedAddress, exposureSubject, 5),
				exposureTransfer(exposureSubject, screeningListedAddress, 6),
			},
			wantStatus: ExposureStatusExposed,
			wantCount:  2,
		},
		{
			name: "a path that is not possible in time",
			transfers: []domain.Transfer{
				exposureTransfer(screeningListedAddress, exposureHopA, 9),
				exposureTransfer(exposureHopA, exposureSubject, 5),
			},
			wantStatus: ExposureStatusNoneFound,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			graph := &fakeExposureGraph{transfers: test.transfers}
			response, err := newExposureTestService(graph, newScreeningTestRepository()).TraceAddress(
				context.Background(), ExposureRequest{Address: exposureSubject},
			)
			if err != nil {
				t.Fatalf("trace: %v", err)
			}
			if response.Status != test.wantStatus || len(response.Findings) != test.wantCount {
				t.Fatalf("status = %q with %d findings, want %q with %d", response.Status, len(response.Findings), test.wantStatus, test.wantCount)
			}
			if response.Findings == nil {
				t.Fatal("findings must be an empty list, not null")
			}
		})
	}
}

func TestExposureServiceScreensTheAddressItself(t *testing.T) {
	t.Parallel()

	response, err := newExposureTestService(&fakeExposureGraph{}, newScreeningTestRepository()).TraceAddress(
		context.Background(), ExposureRequest{Address: screeningListedAddress},
	)
	if err != nil {
		t.Fatalf("trace: %v", err)
	}
	if response.Direct.Status != ScreeningStatusListed || len(response.Direct.Matches) != 1 {
		t.Fatalf("direct = %+v, want listed with one match", response.Direct)
	}
	// Exposure is about other addresses; the address's own listing is in direct.
	if response.Status != ExposureStatusNoneFound {
		t.Fatalf("status = %q, want %q", response.Status, ExposureStatusNoneFound)
	}
}

func TestExposureServiceReportsWhereTheTraceStopped(t *testing.T) {
	t.Parallel()

	graph := &fakeExposureGraph{
		transfers: []domain.Transfer{
			exposureTransfer(exposureService, exposureSubject, 9),
			exposureTransfer(screeningListedAddress, exposureService, 3),
			exposureTransfer(exposureHopA, exposureSubject, 8),
			exposureTransfer(screeningListedAddress, exposureHopA, 1),
		},
		entityTypes: map[string][]string{exposureService: {"exchange"}},
	}
	// a has three more senders, which puts it over a limit of three.
	for index := 0; index < 3; index++ {
		sender := fmt.Sprintf("0x%040x", 0xc0+index)
		graph.transfers = append(graph.transfers, exposureTransfer(sender, exposureHopA, 2+index))
	}

	service := newExposureTestService(graph, newScreeningTestRepository())
	service.Limits.MaxTransfersPerAddress = 3

	response, err := service.TraceAddress(context.Background(), ExposureRequest{Address: exposureSubject, Direction: "inbound"})
	if err != nil {
		t.Fatalf("trace: %v", err)
	}

	if response.Status != ExposureStatusNoneFound {
		t.Fatalf("status = %q, want none found: both paths run through an address that is not followed", response.Status)
	}
	if len(response.Coverage) != 1 {
		t.Fatalf("coverage entries = %d, want 1", len(response.Coverage))
	}
	coverage := response.Coverage[0]
	if want := []ExposureServiceStop{{Address: exposureService, EntityType: "exchange"}}; !reflect.DeepEqual(coverage.StoppedAtServices, want) {
		t.Fatalf("stopped at = %+v, want %+v", coverage.StoppedAtServices, want)
	}
	if want := []string{exposureHopA}; !reflect.DeepEqual(coverage.SkippedHighActivity, want) {
		t.Fatalf("skipped = %v, want %v", coverage.SkippedHighActivity, want)
	}
	if response.Limits.MaxTransfersPerAddress != 3 {
		t.Fatalf("limits = %+v", response.Limits)
	}
}

func TestExposureServiceReadsOncePerHopWithBounds(t *testing.T) {
	t.Parallel()

	graph := &fakeExposureGraph{transfers: []domain.Transfer{
		exposureTransfer(exposureHopA, exposureSubject, 5),
		exposureTransfer(exposureHopB, exposureHopA, 4),
	}}
	sanctions := newScreeningTestRepository()

	_, err := newExposureTestService(graph, sanctions).TraceAddress(context.Background(), ExposureRequest{
		Address: exposureSubject, Direction: "inbound", MaxHops: 2,
	})
	if err != nil {
		t.Fatalf("trace: %v", err)
	}

	if len(graph.reads) != 2 {
		t.Fatalf("transfer reads = %d, want one per hop (2)", len(graph.reads))
	}
	first, second := graph.reads[0], graph.reads[1]
	if first.limit != 101 || second.limit != 101 {
		t.Fatalf("read limits = %d, %d; want one more than the per-address limit", first.limit, second.limit)
	}
	if want := []domain.ExposureFrontierEntry{{Address: exposureSubject}}; !reflect.DeepEqual(first.frontier, want) {
		t.Fatalf("first frontier = %+v, want the subject without a bound", first.frontier)
	}
	if want := []domain.ExposureFrontierEntry{{Address: exposureHopA, Bound: exposureDay(5)}}; !reflect.DeepEqual(second.frontier, want) {
		t.Fatalf("second frontier = %+v, want a bounded by its payment to the subject", second.frontier)
	}

	// One direct screening of the subject, then one sanctions lookup per hop
	// for the far ends of that hop's transfers.
	wantLookups := [][]string{{exposureSubject}, {exposureHopA}, {exposureHopB}}
	if !reflect.DeepEqual(sanctions.lookups, wantLookups) {
		t.Fatalf("sanctions lookups = %v, want %v", sanctions.lookups, wantLookups)
	}
}

func TestExposureServiceRejectsInvalidRequests(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		request ExposureRequest
		want    string
	}{
		{name: "empty address", request: ExposureRequest{Address: " "}, want: "is empty"},
		{name: "malformed 0x address", request: ExposureRequest{Address: "0x1234"}, want: "20-byte hex address"},
		{name: "address of another chain", request: ExposureRequest{Address: "bc1qxy2kgdygjrsqtzq2n0yrf2493p83kkfjhx0wlh"}, want: "EVM addresses only"},
		{name: "unknown direction", request: ExposureRequest{Address: exposureSubject, Direction: "sideways"}, want: "direction must be"},
		{name: "negative hops", request: ExposureRequest{Address: exposureSubject, MaxHops: -1}, want: "maxHops must be between 1 and 5"},
		{name: "too many hops", request: ExposureRequest{Address: exposureSubject, MaxHops: 6}, want: "maxHops must be between 1 and 5"},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			graph := &fakeExposureGraph{}
			_, err := newExposureTestService(graph, newScreeningTestRepository()).TraceAddress(context.Background(), test.request)
			if !errors.Is(err, ErrScreeningInvalidRequest) {
				t.Fatalf("error = %v, want an invalid request", err)
			}
			if !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %q, want it to mention %q", err.Error(), test.want)
			}
			if len(graph.reads) != 0 {
				t.Fatalf("an invalid request read transfers %d times", len(graph.reads))
			}
		})
	}
}

func TestExposureServiceUnavailable(t *testing.T) {
	t.Parallel()

	t.Run("no sanctions list stored", func(t *testing.T) {
		t.Parallel()

		sanctions := newScreeningTestRepository()
		sanctions.stateErr = db.ErrSanctionsListNotSynced
		graph := &fakeExposureGraph{}

		_, err := newExposureTestService(graph, sanctions).TraceAddress(context.Background(), ExposureRequest{Address: exposureSubject})
		if !errors.Is(err, ErrScreeningUnavailable) {
			t.Fatalf("error = %v, want screening unavailable", err)
		}
		if len(graph.reads) != 0 {
			t.Fatal("transfers were read without a list to compare against")
		}
	})

	t.Run("no transfer data configured", func(t *testing.T) {
		t.Parallel()

		service := NewExposureService(
			repository.NewQueryBackedExposureGraphRepository(nil),
			newScreeningTestService(newScreeningTestRepository()),
		)
		_, err := service.TraceAddress(context.Background(), ExposureRequest{Address: exposureSubject})
		if !errors.Is(err, ErrExposureUnavailable) {
			t.Fatalf("error = %v, want exposure unavailable, never an empty result", err)
		}
	})

	t.Run("no dependencies", func(t *testing.T) {
		t.Parallel()

		var missing *ExposureService
		if _, err := missing.TraceAddress(context.Background(), ExposureRequest{Address: exposureSubject}); !errors.Is(err, ErrExposureUnavailable) {
			t.Fatalf("nil service: error = %v", err)
		}
		if _, err := NewExposureService(&fakeExposureGraph{}, nil).TraceAddress(context.Background(), ExposureRequest{Address: exposureSubject}); !errors.Is(err, ErrScreeningUnavailable) {
			t.Fatalf("nil screening: error = %v", err)
		}
	})
}

func TestExposureServicePassesThroughStorageErrors(t *testing.T) {
	t.Parallel()

	storageErr := errors.New("connection reset")
	transfers := []domain.Transfer{exposureTransfer(exposureHopA, exposureSubject, 5)}

	t.Run("transfers", func(t *testing.T) {
		t.Parallel()

		graph := &fakeExposureGraph{transfersErr: storageErr}
		_, err := newExposureTestService(graph, newScreeningTestRepository()).TraceAddress(context.Background(), ExposureRequest{Address: exposureSubject})
		if !errors.Is(err, storageErr) {
			t.Fatalf("error = %v, want the storage error", err)
		}
	})

	t.Run("entity types", func(t *testing.T) {
		t.Parallel()

		graph := &fakeExposureGraph{transfers: transfers, entityErr: storageErr}
		_, err := newExposureTestService(graph, newScreeningTestRepository()).TraceAddress(context.Background(), ExposureRequest{Address: exposureSubject})
		if !errors.Is(err, storageErr) {
			t.Fatalf("error = %v, want the storage error", err)
		}
	})

	t.Run("cancelled request", func(t *testing.T) {
		t.Parallel()

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		graph := &fakeExposureGraph{transfers: transfers}
		_, err := newExposureTestService(graph, newScreeningTestRepository()).TraceAddress(ctx, ExposureRequest{Address: exposureSubject})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if len(graph.reads) != 0 {
			t.Fatalf("a cancelled request read transfers %d times", len(graph.reads))
		}
	})
}
