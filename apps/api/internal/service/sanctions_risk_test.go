package service

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/qorvi/qorvi/apps/api/internal/repository"
	"github.com/qorvi/qorvi/packages/db"
	"github.com/qorvi/qorvi/packages/domain"
)

func newRiskTestService(graph *fakeExposureGraph, sanctions *fakeSanctionsScreeningRepository) *SanctionsRiskService {
	return NewSanctionsRiskService(newExposureTestService(graph, sanctions))
}

func TestSanctionsRiskServiceLevels(t *testing.T) {
	t.Parallel()

	// The test list designates its listed address on 2022-11-08.
	beforeListing := exposureTransfer(exposureSubject, screeningListedAddress, 1)
	beforeListing.ObservedAt = time.Date(2021, time.May, 1, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name      string
		address   string
		transfers []domain.Transfer
		wantLevel string
		wantRules []string
	}{
		{
			name:      "no transfers",
			address:   exposureSubject,
			wantLevel: "none",
			wantRules: []string{},
		},
		{
			name:      "the address is listed",
			address:   screeningListedAddress,
			wantLevel: "critical",
			wantRules: []string{"listed"},
		},
		{
			name:      "the address was removed from the list",
			address:   screeningDelistedAddress,
			wantLevel: "medium",
			wantRules: []string{"delisted"},
		},
		{
			name:      "paid a listed address",
			address:   exposureSubject,
			transfers: []domain.Transfer{exposureTransfer(exposureSubject, screeningListedAddress, 5)},
			wantLevel: "high",
			wantRules: []string{"direct_transfer_with_listed"},
		},
		{
			name:      "paid an address before it was listed",
			address:   exposureSubject,
			transfers: []domain.Transfer{beforeListing},
			wantLevel: "medium",
			wantRules: []string{"direct_transfer_before_listing"},
		},
		{
			name:    "funds from a listed address through one address",
			address: exposureSubject,
			transfers: []domain.Transfer{
				exposureTransfer(screeningListedAddress, exposureHopA, 3),
				exposureTransfer(exposureHopA, exposureSubject, 5),
			},
			wantLevel: "medium",
			wantRules: []string{"two_hops_from_listed"},
		},
		{
			name:    "funds from a listed address through two addresses",
			address: exposureSubject,
			transfers: []domain.Transfer{
				exposureTransfer(screeningListedAddress, exposureHopB, 2),
				exposureTransfer(exposureHopB, exposureHopA, 3),
				exposureTransfer(exposureHopA, exposureSubject, 5),
			},
			wantLevel: "low",
			wantRules: []string{"three_or_more_hops_from_listed"},
		},
		{
			name:      "received from a delisted address",
			address:   exposureSubject,
			transfers: []domain.Transfer{exposureTransfer(screeningDelistedAddress, exposureSubject, 5)},
			wantLevel: "low",
			wantRules: []string{"path_to_delisted"},
		},
		{
			name:    "the highest reason sets the level",
			address: exposureSubject,
			transfers: []domain.Transfer{
				exposureTransfer(screeningDelistedAddress, exposureSubject, 5),
				exposureTransfer(exposureSubject, screeningListedAddress, 6),
			},
			wantLevel: "high",
			wantRules: []string{"direct_transfer_with_listed", "path_to_delisted"},
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			graph := &fakeExposureGraph{transfers: test.transfers}
			response, err := newRiskTestService(graph, newScreeningTestRepository()).AssessAddress(
				context.Background(), ExposureRequest{Address: test.address},
			)
			if err != nil {
				t.Fatalf("assess: %v", err)
			}
			rules := make([]string, 0, len(response.Reasons))
			for _, reason := range response.Reasons {
				rules = append(rules, reason.Rule)
			}
			if response.Level != test.wantLevel || !reflect.DeepEqual(rules, test.wantRules) {
				t.Fatalf("level = %q rules = %v, want %q %v", response.Level, rules, test.wantLevel, test.wantRules)
			}
			if response.Incomplete {
				t.Fatal("incomplete without a limit being hit")
			}
		})
	}
}

func TestSanctionsRiskServiceReasonsCarryEvidence(t *testing.T) {
	t.Parallel()

	graph := &fakeExposureGraph{transfers: []domain.Transfer{
		exposureTransfer(screeningListedAddress, exposureHopA, 3),
		exposureTransfer(exposureHopA, exposureSubject, 5),
	}}

	response, err := newRiskTestService(graph, newScreeningTestRepository()).AssessAddress(context.Background(), ExposureRequest{
		Address: "0x00000000000000000000000000000000000000F1", Direction: "inbound",
	})
	if err != nil {
		t.Fatalf("assess: %v", err)
	}

	if response.Address != "0x00000000000000000000000000000000000000F1" || response.NormalizedAddress != exposureSubject || response.Chain != "evm" {
		t.Fatalf("address fields = %q %q %q", response.Address, response.NormalizedAddress, response.Chain)
	}
	if response.List.PublishedOn != "2026-12-18" {
		t.Fatalf("list = %+v", response.List)
	}
	if len(response.Reasons) != 1 {
		t.Fatalf("reasons = %+v, want 1", response.Reasons)
	}
	reason := response.Reasons[0]
	if reason.Rule != "two_hops_from_listed" || reason.Level != "medium" || reason.Side != "inbound" || reason.Hops != 2 ||
		reason.SanctionedAddress != screeningListedAddress || reason.Status != ScreeningStatusListed {
		t.Fatalf("reason = %+v", reason)
	}
	if reason.AfterListing == nil || !*reason.AfterListing {
		t.Fatalf("afterListing = %v, want true", reason.AfterListing)
	}
	if len(reason.Matches) != 1 || reason.Matches[0].EntityName != "Example Party 100" {
		t.Fatalf("matches = %+v", reason.Matches)
	}
	if len(reason.Path) != 2 || reason.Path[0].From != screeningListedAddress || reason.Path[1].To != exposureSubject || reason.Path[0].TxHash == "" {
		t.Fatalf("path = %+v", reason.Path)
	}
	if want := (ExposureAmount{Amount: "2500", TokenSymbol: "USDT", TokenAddress: "0xdac17f958d2ee523a2206206994597c13d831ec7"}); reason.MaxAmount == nil || *reason.MaxAmount != want {
		t.Fatalf("maxAmount = %+v, want %+v", reason.MaxAmount, want)
	}
	if len(response.Coverage) != 1 || response.Coverage[0].Direction != "inbound" || response.Limits.MaxHops != 3 {
		t.Fatalf("coverage = %+v limits = %+v", response.Coverage, response.Limits)
	}
}

func TestSanctionsRiskServiceSmallInboundAmounts(t *testing.T) {
	t.Parallel()

	eth := func(from string, to string, dayOfYear int, amount string) domain.Transfer {
		transfer := exposureTransfer(from, to, dayOfYear)
		transfer.Amount, transfer.TokenSymbol, transfer.TokenAddress = amount, "ETH", ""
		return transfer
	}
	usdt := func(from string, to string, dayOfYear int, amount string) domain.Transfer {
		transfer := exposureTransfer(from, to, dayOfYear)
		transfer.Amount = amount
		return transfer
	}

	tests := []struct {
		name       string
		transfers  []domain.Transfer
		wantLevel  string
		wantRule   string
		wantAmount string
	}{
		{
			name:       "0.1 ETH sent straight in from a listed address",
			transfers:  []domain.Transfer{eth(screeningListedAddress, exposureSubject, 5, "0.1")},
			wantLevel:  "low",
			wantRule:   "small_inbound_from_listed",
			wantAmount: "0.1",
		},
		{
			name:       "exactly the small amount",
			transfers:  []domain.Transfer{eth(screeningListedAddress, exposureSubject, 5, "0.1"), eth(screeningListedAddress, exposureSubject, 6, "0.1")},
			wantLevel:  "low",
			wantRule:   "small_inbound_from_listed",
			wantAmount: "0.2",
		},
		{
			name:       "small transfers that add up to more",
			transfers:  []domain.Transfer{eth(screeningListedAddress, exposureSubject, 5, "0.1"), eth(screeningListedAddress, exposureSubject, 6, "0.1"), eth(screeningListedAddress, exposureSubject, 7, "0.1")},
			wantLevel:  "high",
			wantRule:   "direct_transfer_with_listed",
			wantAmount: "0.3",
		},
		{
			name: "a small direct transfer next to a larger one through another address",
			transfers: []domain.Transfer{
				eth(screeningListedAddress, exposureSubject, 9, "0.1"),
				eth(screeningListedAddress, exposureHopA, 3, "50"),
				eth(exposureHopA, exposureSubject, 5, "30"),
			},
			wantLevel:  "high",
			wantRule:   "direct_transfer_with_listed",
			wantAmount: "30.1",
		},
		{
			name: "little came through, though much went in at the far end",
			transfers: []domain.Transfer{
				eth(screeningListedAddress, exposureHopA, 3, "50"),
				eth(exposureHopA, exposureSubject, 5, "0.05"),
			},
			wantLevel:  "low",
			wantRule:   "small_inbound_from_listed",
			wantAmount: "0.05",
		},
		{
			name:       "a stablecoin at its small amount",
			transfers:  []domain.Transfer{usdt(screeningListedAddress, exposureSubject, 5, "1000")},
			wantLevel:  "low",
			wantRule:   "small_inbound_from_listed",
			wantAmount: "1000",
		},
		{
			name:       "a stablecoin above it",
			transfers:  []domain.Transfer{usdt(screeningListedAddress, exposureSubject, 5, "1000.5")},
			wantLevel:  "high",
			wantRule:   "direct_transfer_with_listed",
			wantAmount: "1000.5",
		},
		{
			name:       "a small amount paid out to a listed address stays high",
			transfers:  []domain.Transfer{eth(exposureSubject, screeningListedAddress, 5, "0.001")},
			wantLevel:  "high",
			wantRule:   "direct_transfer_with_listed",
			wantAmount: "0.001",
		},
		{
			name: "an unknown amount gets no benefit of the doubt",
			transfers: []domain.Transfer{
				eth(screeningListedAddress, exposureSubject, 5, "0.1"),
				{From: screeningListedAddress, To: exposureSubject, TxHash: "0xnft", ObservedAt: exposureDay(6), TokenSymbol: "APE", TokenAddress: "0x00000000000000000000000000000000000000ee"},
			},
			wantLevel: "high",
			wantRule:  "direct_transfer_with_listed",
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			response, err := newRiskTestService(&fakeExposureGraph{transfers: test.transfers}, newScreeningTestRepository()).
				AssessAddress(context.Background(), ExposureRequest{Address: exposureSubject})
			if err != nil {
				t.Fatalf("assess: %v", err)
			}
			if response.Level != test.wantLevel || len(response.Reasons) != 1 || response.Reasons[0].Rule != test.wantRule {
				t.Fatalf("level %q reasons %+v, want %q by %q", response.Level, response.Reasons, test.wantLevel, test.wantRule)
			}
			got := ""
			if amount := response.Reasons[0].MaxAmount; amount != nil {
				got = amount.Amount
			}
			if got != test.wantAmount {
				t.Fatalf("maxAmount = %q, want %q", got, test.wantAmount)
			}
			// The reason stays, whatever its level.
			if response.Reasons[0].SanctionedAddress != screeningListedAddress || len(response.Reasons[0].Path) == 0 {
				t.Fatalf("reason lost its evidence: %+v", response.Reasons[0])
			}
		})
	}
}

func TestSanctionsRiskServiceSelfReason(t *testing.T) {
	t.Parallel()

	response, err := newRiskTestService(&fakeExposureGraph{}, newScreeningTestRepository()).AssessAddress(
		context.Background(), ExposureRequest{Address: screeningDelistedAddress},
	)
	if err != nil {
		t.Fatalf("assess: %v", err)
	}
	reason := response.Reasons[0]
	if reason.Side != "self" || reason.Hops != 0 || reason.SanctionedAddress != screeningDelistedAddress || reason.Status != ScreeningStatusDelisted {
		t.Fatalf("reason = %+v", reason)
	}
	if reason.AfterListing != nil || reason.Path == nil || len(reason.Path) != 0 || len(reason.Matches) != 1 {
		t.Fatalf("a self reason has no path: %+v", reason)
	}
}

func TestSanctionsRiskServiceMarksACutTraceIncomplete(t *testing.T) {
	t.Parallel()

	graph := &fakeExposureGraph{}
	// More senders than the per-address limit allows the trace to follow.
	for index := 0; index < 4; index++ {
		graph.transfers = append(graph.transfers, exposureTransfer(exposureHopA[:len(exposureHopA)-1]+string(rune('1'+index)), exposureSubject, 2+index))
	}
	service := newRiskTestService(graph, newScreeningTestRepository())
	service.exposure.Limits.MaxTransfersPerAddress = 3

	response, err := service.AssessAddress(context.Background(), ExposureRequest{Address: exposureSubject, Direction: "inbound"})
	if err != nil {
		t.Fatalf("assess: %v", err)
	}
	if response.Level != "none" || !response.Incomplete {
		t.Fatalf("level = %q incomplete = %v, want none and incomplete", response.Level, response.Incomplete)
	}
	if !response.Coverage[0].Truncated {
		t.Fatalf("coverage = %+v, want truncated", response.Coverage[0])
	}
}

func TestSanctionsRiskServiceErrors(t *testing.T) {
	t.Parallel()

	t.Run("invalid request", func(t *testing.T) {
		t.Parallel()

		_, err := newRiskTestService(&fakeExposureGraph{}, newScreeningTestRepository()).AssessAddress(
			context.Background(), ExposureRequest{Address: "0x1234"},
		)
		if !errors.Is(err, ErrScreeningInvalidRequest) {
			t.Fatalf("error = %v, want an invalid request", err)
		}
	})

	t.Run("no list stored", func(t *testing.T) {
		t.Parallel()

		sanctions := newScreeningTestRepository()
		sanctions.stateErr = db.ErrSanctionsListNotSynced
		_, err := newRiskTestService(&fakeExposureGraph{}, sanctions).AssessAddress(context.Background(), ExposureRequest{Address: exposureSubject})
		if !errors.Is(err, ErrScreeningUnavailable) {
			t.Fatalf("error = %v, want screening unavailable", err)
		}
	})

	t.Run("no transfer data", func(t *testing.T) {
		t.Parallel()

		service := NewSanctionsRiskService(NewExposureService(
			repository.NewQueryBackedExposureGraphRepository(nil),
			newScreeningTestService(newScreeningTestRepository()),
		))
		_, err := service.AssessAddress(context.Background(), ExposureRequest{Address: exposureSubject})
		if !errors.Is(err, ErrExposureUnavailable) {
			t.Fatalf("error = %v, want exposure unavailable, never a level of none", err)
		}
	})

	t.Run("no dependencies", func(t *testing.T) {
		t.Parallel()

		var missing *SanctionsRiskService
		if _, err := missing.AssessAddress(context.Background(), ExposureRequest{Address: exposureSubject}); !errors.Is(err, ErrExposureUnavailable) {
			t.Fatalf("nil service: error = %v", err)
		}
		if _, err := NewSanctionsRiskService(nil).AssessAddress(context.Background(), ExposureRequest{Address: exposureSubject}); !errors.Is(err, ErrExposureUnavailable) {
			t.Fatalf("nil exposure: error = %v", err)
		}
	})
}
