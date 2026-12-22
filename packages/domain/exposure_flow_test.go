package domain

import (
	"fmt"
	"math/big"
	"math/rand"
	"testing"
)

// paid is a transfer of an amount of the native asset.
func paid(from string, to string, dayOfYear int, amount string) Transfer {
	out := transfer(from, to, dayOfYear)
	out.Amount = amount
	return out
}

// paidToken is a transfer of an amount of a token contract.
func paidToken(from string, to string, dayOfYear int, amount string, tokenAddress string, symbol string) Transfer {
	out := paid(from, to, dayOfYear, amount)
	out.TokenAddress, out.TokenSymbol = tokenAddress, symbol
	return out
}

func maxAmountString(amount *ExposureTokenAmount) string {
	if amount == nil {
		return "unknown"
	}
	return amount.Amount + " " + amount.TokenKey()
}

func TestExposureMaxFlow(t *testing.T) {
	t.Parallel()

	const usdt = "0xdac17f958d2ee523a2206206994597c13d831ec7"

	tests := []struct {
		name      string
		transfers []Transfer
		want      string
	}{
		{
			name:      "one transfer",
			transfers: []Transfer{paid("s", "t", 1, "0.1")},
			want:      "0.1 native:ETH",
		},
		{
			name:      "a path carries no more than its smallest transfer",
			transfers: []Transfer{paid("s", "a", 1, "50"), paid("a", "b", 2, "0.4"), paid("b", "t", 3, "7")},
			want:      "0.4 native:ETH",
		},
		{
			name:      "several transfers between the same two addresses add up",
			transfers: []Transfer{paid("s", "t", 1, "0.1"), paid("s", "t", 2, "0.25"), paid("s", "t", 3, "1")},
			want:      "1.35 native:ETH",
		},
		{
			name: "separate paths add up",
			transfers: []Transfer{
				paid("s", "t", 1, "0.1"),
				paid("s", "b", 1, "50"), paid("b", "t", 2, "30"),
			},
			want: "30.1 native:ETH",
		},
		{
			name: "paths that share a transfer are held by it",
			transfers: []Transfer{
				paid("s", "a", 1, "5"),
				paid("a", "b", 2, "3"), paid("b", "t", 3, "9"),
				paid("a", "c", 2, "4"), paid("c", "t", 3, "9"),
			},
			want: "5 native:ETH",
		},
		{
			name: "a later route can take back part of an earlier one",
			// The shortest route s>a>d>t takes a>d first. The other two
			// routes then need s>a>c>t and s>b>d>t, which only fit if the
			// first route gives a>d back.
			transfers: []Transfer{
				paid("s", "a", 1, "1"), paid("s", "b", 1, "1"),
				paid("a", "d", 2, "1"), paid("a", "c", 2, "1"), paid("b", "d", 2, "1"),
				paid("c", "t", 3, "1"), paid("d", "t", 3, "1"),
			},
			want: "2 native:ETH",
		},
		{
			name: "transfers going round in a circle add nothing",
			transfers: []Transfer{
				paid("s", "a", 1, "2"), paid("a", "t", 2, "2"),
				paid("a", "b", 2, "100"), paid("b", "a", 3, "100"),
			},
			want: "2 native:ETH",
		},
		{
			name: "what leaves the sink or enters the source is ignored",
			transfers: []Transfer{
				paid("s", "t", 1, "1"),
				{From: "t", To: "a", TxHash: "nft-out", ObservedAt: day(2)},
				{From: "a", To: "s", TxHash: "nft-back", ObservedAt: day(3)},
				paid("a", "t", 4, "9"),
			},
			want: "1 native:ETH",
		},
		{
			name: "a transfer without an amount off the route does not matter",
			transfers: []Transfer{
				paid("s", "a", 1, "3"), paid("a", "t", 2, "2"),
				{From: "x", To: "t", TxHash: "nft", ObservedAt: day(2), TokenAddress: "0xnft", TokenSymbol: "APE"},
			},
			want: "2 native:ETH",
		},
		{
			name: "a transfer without an amount that leads nowhere does not matter",
			transfers: []Transfer{
				paid("s", "a", 1, "3"), paid("a", "t", 2, "2"),
				{From: "s", To: "y", TxHash: "nft", ObservedAt: day(2), TokenAddress: "0xnft", TokenSymbol: "APE"},
			},
			want: "2 native:ETH",
		},
		{
			name: "a transfer without an amount on the route makes the amount unknown",
			transfers: []Transfer{
				paid("s", "a", 1, "3"), paid("a", "t", 2, "2"),
				{From: "s", To: "t", TxHash: "nft", ObservedAt: day(2), TokenAddress: "0xnft", TokenSymbol: "APE"},
			},
			want: "unknown",
		},
		{
			name: "a transfer without a token on the route makes the amount unknown",
			transfers: []Transfer{
				paid("s", "a", 1, "3"),
				{From: "a", To: "t", TxHash: "bare", ObservedAt: day(2), Amount: "2"},
			},
			want: "unknown",
		},
		{
			name: "a change of token on the route makes the amount unknown",
			transfers: []Transfer{
				paidToken("s", "a", 1, "5000", usdt, "USDT"),
				paid("a", "t", 2, "2"),
			},
			want: "unknown",
		},
		{
			name: "a second token on another route makes the amount unknown",
			transfers: []Transfer{
				paid("s", "t", 1, "0.1"),
				paidToken("s", "t", 2, "5000", usdt, "USDT"),
			},
			want: "unknown",
		},
		{
			name: "a token is told by its contract, not by its symbol",
			transfers: []Transfer{
				paidToken("s", "a", 1, "5", usdt, "USDT"),
				paidToken("a", "t", 2, "5", "0x00000000000000000000000000000000000000aa", "USDT"),
			},
			want: "unknown",
		},
		{
			name: "one token all the way",
			transfers: []Transfer{
				paidToken("s", "a", 1, "5000", usdt, "USDT"),
				paidToken("a", "t", 2, "120.5", "0xDAC17F958D2ee523a2206206994597C13D831ec7", "USDT"),
			},
			want: "120.5 " + usdt,
		},
		{
			name:      "amounts written with an exponent",
			transfers: []Transfer{paid("s", "a", 1, "1e-05"), paid("a", "t", 2, "3")},
			want:      "0.00001 native:ETH",
		},
		{
			name:      "amounts beyond what a float holds exactly",
			transfers: []Transfer{paid("s", "t", 1, "0.1"), paid("s", "t", 2, "0.2")},
			want:      "0.3 native:ETH",
		},
		{
			name:      "a negative amount is not an amount",
			transfers: []Transfer{paid("s", "t", 1, "-1")},
			want:      "unknown",
		},
		{
			name:      "no route",
			transfers: []Transfer{paid("s", "a", 1, "1"), paid("b", "t", 2, "1")},
			want:      "unknown",
		},
	}

	for _, test := range tests {
		if got := maxAmountString(exposureMaxFlow(test.transfers, "s", "t")); got != test.want {
			t.Errorf("%s: max amount = %s, want %s", test.name, got, test.want)
		}
	}
}

// The maximum flow of a graph equals the capacity of its smallest cut: the
// least total of transfers that has to be removed to separate the source
// from the sink. The cut is easy to compute the slow way, by trying every
// way of splitting the addresses in two, so it checks the fast way.
func TestExposureMaxFlowEqualsTheSmallestCut(t *testing.T) {
	t.Parallel()

	random := rand.New(rand.NewSource(20260107))
	addresses := []string{"s", "a", "b", "c", "d", "e", "t"}

	for round := 0; round < 400; round++ {
		var transfers []Transfer
		for count := random.Intn(18); count > 0; count-- {
			from := addresses[random.Intn(len(addresses))]
			to := addresses[random.Intn(len(addresses))]
			if from == to {
				continue
			}
			amount := fmt.Sprintf("%d.%02d", random.Intn(9), random.Intn(100))
			transfers = append(transfers, paid(from, to, len(transfers)+1, amount))
		}

		want, connected := smallestCut(addresses, transfers)
		got := exposureMaxFlow(transfers, "s", "t")
		switch {
		case !connected:
			if got != nil {
				t.Fatalf("round %d: no route, but max amount = %s\n%v", round, got.Amount, transfers)
			}
		case got == nil:
			t.Fatalf("round %d: max amount unknown, the smallest cut is %s\n%v", round, formatExposureAmount(want), transfers)
		default:
			if order, ok := CompareExposureAmounts(got.Amount, formatExposureAmount(want)); !ok || order != 0 {
				t.Fatalf("round %d: max amount = %s, the smallest cut is %s\n%v", round, got.Amount, formatExposureAmount(want), transfers)
			}
		}
	}
}

// smallestCut tries every split of the addresses with "s" on one side and
// "t" on the other, and returns the least total crossing from the s side to
// the t side. connected is false when no transfers lead from s to t at all.
func smallestCut(addresses []string, transfers []Transfer) (smallest *big.Rat, connected bool) {
	reached := map[string]bool{"s": true}
	for changed := true; changed; {
		changed = false
		for _, edge := range transfers {
			if reached[edge.From] && !reached[edge.To] {
				reached[edge.To], changed = true, true
			}
		}
	}
	if !reached["t"] {
		return nil, false
	}

	middle := addresses[1 : len(addresses)-1]
	for mask := 0; mask < 1<<len(middle); mask++ {
		sourceSide := map[string]bool{"s": true}
		for bit, address := range middle {
			if mask&(1<<bit) != 0 {
				sourceSide[address] = true
			}
		}
		crossing := new(big.Rat)
		for _, edge := range transfers {
			if sourceSide[edge.From] && !sourceSide[edge.To] {
				amount, _ := parseExposureAmount(edge.Amount)
				crossing.Add(crossing, amount)
			}
		}
		if smallest == nil || crossing.Cmp(smallest) < 0 {
			smallest = crossing
		}
	}
	return smallest, true
}

func findingFor(t *testing.T, trace *ExposureTrace, sanctioned string) ExposureFinding {
	t.Helper()
	for _, finding := range trace.Findings() {
		if finding.Address == sanctioned {
			return finding
		}
	}
	t.Fatalf("no finding for %q", sanctioned)
	return ExposureFinding{}
}

func TestExposureTraceMaxAmount(t *testing.T) {
	t.Parallel()

	t.Run("a small amount sent straight in", func(t *testing.T) {
		trace := runExposureTrace("subject", ExposureDirectionInbound, ExposureLimits{},
			[]Transfer{paid("s", "subject", 10, "0.1"), paid("friend", "subject", 11, "40")},
			listed("s"), nil)
		if got := maxAmountString(findingFor(t, trace, "s").MaxAmount); got != "0.1 native:ETH" {
			t.Fatalf("max amount = %s", got)
		}
	})

	t.Run("a small direct transfer does not hide a larger one through another address", func(t *testing.T) {
		trace := runExposureTrace("subject", ExposureDirectionInbound, ExposureLimits{},
			[]Transfer{
				paid("s", "subject", 10, "0.1"),
				paid("s", "b", 5, "50"), paid("b", "subject", 6, "30"),
			},
			listed("s"), nil)
		finding := findingFor(t, trace, "s")
		if finding.Hops != 1 {
			t.Fatalf("hops = %d, the direct transfer is the nearest path", finding.Hops)
		}
		if got := maxAmountString(finding.MaxAmount); got != "30.1 native:ETH" {
			t.Fatalf("max amount = %s", got)
		}
	})

	t.Run("a transfer the time rule rules out is not counted", func(t *testing.T) {
		// The 100 arrived at "a" after "a" had last paid the subject, so it
		// cannot have been part of that payment.
		trace := runExposureTrace("subject", ExposureDirectionInbound, ExposureLimits{},
			[]Transfer{
				paid("a", "subject", 5, "10"),
				paid("s", "a", 3, "4"), paid("s", "a", 8, "100"),
			},
			listed("s"), nil)
		if got := maxAmountString(findingFor(t, trace, "s").MaxAmount); got != "4 native:ETH" {
			t.Fatalf("max amount = %s", got)
		}
	})

	t.Run("outbound: what the subject can have sent on to the listed address", func(t *testing.T) {
		trace := runExposureTrace("subject", ExposureDirectionOutbound, ExposureLimits{},
			[]Transfer{paid("subject", "a", 3, "2"), paid("a", "s", 4, "50")},
			listed("s"), nil)
		if got := maxAmountString(findingFor(t, trace, "s").MaxAmount); got != "2 native:ETH" {
			t.Fatalf("max amount = %s", got)
		}
	})

	t.Run("each listed address has its own amount", func(t *testing.T) {
		trace := runExposureTrace("subject", ExposureDirectionInbound, ExposureLimits{},
			[]Transfer{
				paid("dust", "subject", 10, "0.1"),
				paid("big", "a", 4, "80"), paid("a", "subject", 5, "25"),
			},
			listed("dust", "big"), nil)
		if got := maxAmountString(findingFor(t, trace, "dust").MaxAmount); got != "0.1 native:ETH" {
			t.Fatalf("dust: max amount = %s", got)
		}
		if got := maxAmountString(findingFor(t, trace, "big").MaxAmount); got != "25 native:ETH" {
			t.Fatalf("big: max amount = %s", got)
		}
	})

	t.Run("an address read twice is counted once", func(t *testing.T) {
		// "b" is first read with the time bound of its own payment on day 2.
		// The round after, its payment to "a" on day 8 widens the bound and
		// "b" is read again; the transfer of day 1 comes back a second time.
		trace := runExposureTrace("subject", ExposureDirectionInbound, ExposureLimits{MaxHops: 3},
			[]Transfer{
				paid("b", "subject", 2, "1"), paid("a", "subject", 9, "10"), paid("b", "a", 8, "10"),
				paid("s", "b", 1, "3"), paid("s", "b", 6, "4"),
			},
			listed("s"), nil)
		if got := maxAmountString(findingFor(t, trace, "s").MaxAmount); got != "7 native:ETH" {
			t.Fatalf("max amount = %s, want the two transfers out of s: 3 + 4", got)
		}
	})

	t.Run("the same transfer returned for both of its wallets is counted once", func(t *testing.T) {
		once := paid("s", "subject", 10, "0.1")
		trace := runExposureTrace("subject", ExposureDirectionInbound, ExposureLimits{},
			[]Transfer{once, once}, listed("s"), nil)
		if got := maxAmountString(findingFor(t, trace, "s").MaxAmount); got != "0.1 native:ETH" {
			t.Fatalf("max amount = %s", got)
		}
	})

	t.Run("what came through an address too busy to follow is not counted", func(t *testing.T) {
		// The trace does not follow "hub", so it finds no path through it and
		// counts no amount through it either. Both follow the same rule.
		transfers := []Transfer{paid("s", "subject", 60, "0.1"), paid("hub", "subject", 50, "30"), paid("s", "hub", 1, "40")}
		for index := 0; index < 3; index++ {
			transfers = append(transfers, paid(fmt.Sprintf("user%d", index), "hub", 2+index, "5"))
		}
		trace := runExposureTrace("subject", ExposureDirectionInbound, ExposureLimits{MaxTransfersPerAddress: 3}, transfers, listed("s"), nil)
		if coverage := trace.Coverage(); len(coverage.SkippedHighActivity) != 1 || coverage.Truncated {
			t.Fatalf("coverage = %+v, want hub skipped and nothing cut", coverage)
		}
		if got := maxAmountString(findingFor(t, trace, "s").MaxAmount); got != "0.1 native:ETH" {
			t.Fatalf("max amount = %s", got)
		}
	})

	t.Run("a trace cut short states no amount", func(t *testing.T) {
		transfers := []Transfer{paid("s", "subject", 50, "0.1")}
		for index := 0; index < 5; index++ {
			transfers = append(transfers, paid(fmt.Sprintf("payer-%d", index), "subject", 10+index, "1"))
		}
		trace := runExposureTrace("subject", ExposureDirectionInbound, ExposureLimits{MaxTransfersPerAddress: 3}, transfers, listed("s"), nil)
		if !trace.Coverage().Truncated {
			t.Fatal("the trace should be truncated")
		}
		if amount := findingFor(t, trace, "s").MaxAmount; amount != nil {
			t.Fatalf("max amount = %s, want none: transfers of the subject were left unread", amount.Amount)
		}

		budget := runExposureTrace("subject", ExposureDirectionInbound, ExposureLimits{MaxAddresses: 1},
			[]Transfer{paid("s", "subject", 50, "0.1"), paid("a", "subject", 40, "1"), paid("b", "subject", 30, "1")},
			listed("s"), nil)
		if !budget.Coverage().Truncated {
			t.Fatal("the trace should be truncated")
		}
		if amount := findingFor(t, budget, "s").MaxAmount; amount != nil {
			t.Fatalf("max amount = %s, want none: addresses were left unvisited", amount.Amount)
		}
	})
}

// The amount feeds the rule table: the celebrity wallets that were sent 0.1
// ETH from a sanctioned mixer in August 2022 are the case the small amount
// rule exists for.
func TestSmallInboundAmountLowersTheLevelOnlyWhenNothingMoreCanHaveArrived(t *testing.T) {
	t.Parallel()

	listedOn := day(1)
	rows := map[string][]SanctionedAddress{"s": {riskRow("s", &listedOn, false)}}

	assess := func(transfers []Transfer) SanctionsRiskAssessment {
		trace := runExposureTrace("subject", ExposureDirectionInbound, ExposureLimits{}, transfers, rows, nil)
		return AssessSanctionsRisk("subject", nil, trace.Findings(), []ExposureCoverage{trace.Coverage()})
	}

	dusted := assess([]Transfer{paid("s", "subject", 10, "0.1")})
	if dusted.Level != SanctionsRiskLow || dusted.Reasons[0].Rule != SanctionsRiskRuleSmallInbound {
		t.Fatalf("dusted: level %q, rule %q", dusted.Level, dusted.Reasons[0].Rule)
	}

	paidInFull := assess([]Transfer{paid("s", "subject", 10, "0.1"), paid("s", "subject", 12, "3")})
	if paidInFull.Level != SanctionsRiskHigh || paidInFull.Reasons[0].Rule != SanctionsRiskRuleDirectTransfer {
		t.Fatalf("paid in full: level %q, rule %q", paidInFull.Level, paidInFull.Reasons[0].Rule)
	}

	// Dust sent straight in must not hide what came through another address.
	masked := assess([]Transfer{paid("s", "subject", 10, "0.1"), paid("s", "b", 5, "50"), paid("b", "subject", 6, "30")})
	if masked.Level != SanctionsRiskHigh || masked.Reasons[0].Rule != SanctionsRiskRuleDirectTransfer {
		t.Fatalf("masked: level %q, rule %q", masked.Level, masked.Reasons[0].Rule)
	}

	// An NFT from the listed address: its worth is unknown, so no benefit of
	// the doubt.
	unknown := assess([]Transfer{
		paid("s", "subject", 10, "0.1"),
		{From: "s", To: "subject", TxHash: "nft", ObservedAt: day(11), TokenAddress: "0xnft", TokenSymbol: "APE"},
	})
	if unknown.Level != SanctionsRiskHigh {
		t.Fatalf("unknown amount: level %q", unknown.Level)
	}

	// The same change is what the scan compares: more arriving later raises
	// the level, which is news.
	before := SanctionsRiskSnapshot{Level: dusted.Level, ReasonKeys: dusted.ReasonKeys(), Revision: 1}
	change := CompareSanctionsRisk(&before, paidInFull)
	if !change.Raised || change.Revision != 2 {
		t.Fatalf("change = %+v, want the level raised and revision 2", change)
	}
}
