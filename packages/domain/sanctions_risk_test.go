package domain

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

func riskRow(address string, listedOn *time.Time, removed bool) SanctionedAddress {
	row := SanctionedAddress{
		ListSource: SanctionsListOFACSDN,
		EntityUID:  "uid-" + address,
		EntityName: "Entity " + address,
		ListedOn:   listedOn,
		Address:    address,
	}
	if removed {
		removedAt := day(300)
		row.RemovedAt = &removedAt
	}
	return row
}

func riskFinding(direction ExposureDirection, sanctioned string, hops int, touchingDay int, row SanctionedAddress) ExposureFinding {
	path := make([]Transfer, 0, hops)
	for step := 0; step < hops; step++ {
		path = append(path, transfer("x", "y", touchingDay))
	}
	return ExposureFinding{Direction: direction, Address: sanctioned, Hops: hops, Path: path, Matches: []SanctionedAddress{row}}
}

// withMaxAmount gives a finding the amount a trace would have computed.
func withMaxAmount(finding ExposureFinding, tokenAddress string, tokenSymbol string, amount string) ExposureFinding {
	finding.MaxAmount = &ExposureTokenAmount{TokenAddress: tokenAddress, TokenSymbol: tokenSymbol, Amount: amount}
	return finding
}

func TestAssessSanctionsRiskRuleTable(t *testing.T) {
	t.Parallel()

	listedOn := day(100)

	tests := []struct {
		name      string
		direct    []SanctionedAddress
		findings  []ExposureFinding
		wantLevel SanctionsRiskLevel
		wantRules []SanctionsRiskRule
	}{
		{
			name:      "nothing known",
			wantLevel: SanctionsRiskNone,
			wantRules: []SanctionsRiskRule{},
		},
		{
			name:      "the address is listed",
			direct:    []SanctionedAddress{riskRow("subject", &listedOn, false)},
			wantLevel: SanctionsRiskCritical,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleListed},
		},
		{
			name:      "the address was listed and removed",
			direct:    []SanctionedAddress{riskRow("subject", &listedOn, true)},
			wantLevel: SanctionsRiskMedium,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleDelisted},
		},
		{
			name: "one active row among removed ones keeps the address listed",
			direct: []SanctionedAddress{
				riskRow("subject", &listedOn, true),
				riskRow("subject", &listedOn, false),
			},
			wantLevel: SanctionsRiskCritical,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleListed},
		},
		{
			name:      "direct transfer after the listing",
			findings:  []ExposureFinding{riskFinding(ExposureDirectionOutbound, "s", 1, 150, riskRow("s", &listedOn, false))},
			wantLevel: SanctionsRiskHigh,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleDirectTransfer},
		},
		{
			name:      "direct transfer on the listing day",
			findings:  []ExposureFinding{riskFinding(ExposureDirectionInbound, "s", 1, 100, riskRow("s", &listedOn, false))},
			wantLevel: SanctionsRiskHigh,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleDirectTransfer},
		},
		{
			name:      "direct transfer before the listing",
			findings:  []ExposureFinding{riskFinding(ExposureDirectionInbound, "s", 1, 50, riskRow("s", &listedOn, false))},
			wantLevel: SanctionsRiskMedium,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleDirectTransferBeforeListing},
		},
		{
			name:      "direct transfer with an unknown listing date is not given the benefit of the doubt",
			findings:  []ExposureFinding{riskFinding(ExposureDirectionInbound, "s", 1, 50, riskRow("s", nil, false))},
			wantLevel: SanctionsRiskHigh,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleDirectTransfer},
		},
		{
			name:      "two hops",
			findings:  []ExposureFinding{riskFinding(ExposureDirectionInbound, "s", 2, 150, riskRow("s", &listedOn, false))},
			wantLevel: SanctionsRiskMedium,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleTwoHops},
		},
		{
			name:      "three hops",
			findings:  []ExposureFinding{riskFinding(ExposureDirectionInbound, "s", 3, 150, riskRow("s", &listedOn, false))},
			wantLevel: SanctionsRiskLow,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleThreeOrMoreHops},
		},
		{
			name:      "five hops",
			findings:  []ExposureFinding{riskFinding(ExposureDirectionOutbound, "s", 5, 150, riskRow("s", &listedOn, false))},
			wantLevel: SanctionsRiskLow,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleThreeOrMoreHops},
		},
		{
			name:      "direct transfer with a delisted address",
			findings:  []ExposureFinding{riskFinding(ExposureDirectionInbound, "s", 1, 150, riskRow("s", &listedOn, true))},
			wantLevel: SanctionsRiskLow,
			wantRules: []SanctionsRiskRule{SanctionsRiskRulePathToDelisted},
		},
		{
			name: "a small amount in, straight from a listed address after the listing",
			findings: []ExposureFinding{
				withMaxAmount(riskFinding(ExposureDirectionInbound, "s", 1, 150, riskRow("s", &listedOn, false)), "", "ETH", "0.1"),
			},
			wantLevel: SanctionsRiskLow,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleSmallInbound},
		},
		{
			name: "a small amount in over two hops",
			findings: []ExposureFinding{
				withMaxAmount(riskFinding(ExposureDirectionInbound, "s", 2, 150, riskRow("s", &listedOn, false)), "", "ETH", "0.05"),
			},
			wantLevel: SanctionsRiskLow,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleSmallInbound},
		},
		{
			name: "an amount in above the small amount keeps the direct transfer rule",
			findings: []ExposureFinding{
				withMaxAmount(riskFinding(ExposureDirectionInbound, "s", 1, 150, riskRow("s", &listedOn, false)), "", "ETH", "0.21"),
			},
			wantLevel: SanctionsRiskHigh,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleDirectTransfer},
		},
		{
			name: "a small amount out is the address's own act and stays high",
			findings: []ExposureFinding{
				withMaxAmount(riskFinding(ExposureDirectionOutbound, "s", 1, 150, riskRow("s", &listedOn, false)), "", "ETH", "0.001"),
			},
			wantLevel: SanctionsRiskHigh,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleDirectTransfer},
		},
		{
			name: "a small amount of a token without a small amount keeps the rule",
			findings: []ExposureFinding{
				withMaxAmount(riskFinding(ExposureDirectionInbound, "s", 1, 150, riskRow("s", &listedOn, false)), "0x00000000000000000000000000000000000000aa", "USDT", "1"),
			},
			wantLevel: SanctionsRiskHigh,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleDirectTransfer},
		},
		{
			name: "a small amount in from a delisted address is still a path to a delisted address",
			findings: []ExposureFinding{
				withMaxAmount(riskFinding(ExposureDirectionInbound, "s", 1, 150, riskRow("s", &listedOn, true)), "", "ETH", "0.1"),
			},
			wantLevel: SanctionsRiskLow,
			wantRules: []SanctionsRiskRule{SanctionsRiskRulePathToDelisted},
		},
		{
			name: "a small amount in from one address does not lower a path to another",
			findings: []ExposureFinding{
				withMaxAmount(riskFinding(ExposureDirectionInbound, "dust", 1, 150, riskRow("dust", &listedOn, false)), "", "ETH", "0.1"),
				withMaxAmount(riskFinding(ExposureDirectionInbound, "mid", 2, 150, riskRow("mid", &listedOn, false)), "", "ETH", "40"),
			},
			wantLevel: SanctionsRiskMedium,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleTwoHops, SanctionsRiskRuleSmallInbound},
		},
		{
			name: "the highest rule sets the level and comes first",
			findings: []ExposureFinding{
				riskFinding(ExposureDirectionInbound, "far", 3, 150, riskRow("far", &listedOn, false)),
				riskFinding(ExposureDirectionOutbound, "near", 1, 150, riskRow("near", &listedOn, false)),
				riskFinding(ExposureDirectionInbound, "gone", 1, 150, riskRow("gone", &listedOn, true)),
				riskFinding(ExposureDirectionInbound, "mid", 2, 150, riskRow("mid", &listedOn, false)),
			},
			wantLevel: SanctionsRiskHigh,
			wantRules: []SanctionsRiskRule{
				SanctionsRiskRuleDirectTransfer,
				SanctionsRiskRuleTwoHops,
				SanctionsRiskRuleThreeOrMoreHops,
				SanctionsRiskRulePathToDelisted,
			},
		},
		{
			name:      "a listed address with paths stays critical",
			direct:    []SanctionedAddress{riskRow("subject", &listedOn, false)},
			findings:  []ExposureFinding{riskFinding(ExposureDirectionOutbound, "s", 1, 150, riskRow("s", &listedOn, false))},
			wantLevel: SanctionsRiskCritical,
			wantRules: []SanctionsRiskRule{SanctionsRiskRuleListed, SanctionsRiskRuleDirectTransfer},
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assessment := AssessSanctionsRisk("subject", test.direct, test.findings, nil)
			if assessment.Level != test.wantLevel {
				t.Fatalf("level = %q, want %q", assessment.Level, test.wantLevel)
			}
			rules := make([]SanctionsRiskRule, 0, len(assessment.Reasons))
			for _, reason := range assessment.Reasons {
				rules = append(rules, reason.Rule)
				if reason.Level != SanctionsRiskRuleLevels[reason.Rule] {
					t.Fatalf("reason %q has level %q, the table says %q", reason.Rule, reason.Level, SanctionsRiskRuleLevels[reason.Rule])
				}
			}
			if !reflect.DeepEqual(rules, test.wantRules) {
				t.Fatalf("rules = %v, want %v", rules, test.wantRules)
			}
			if assessment.Incomplete {
				t.Fatal("incomplete without coverage")
			}
		})
	}
}

func TestSanctionsRiskRuleTableCoversEveryRule(t *testing.T) {
	t.Parallel()

	rules := []SanctionsRiskRule{
		SanctionsRiskRuleListed,
		SanctionsRiskRuleDelisted,
		SanctionsRiskRuleDirectTransfer,
		SanctionsRiskRuleDirectTransferBeforeListing,
		SanctionsRiskRuleTwoHops,
		SanctionsRiskRuleThreeOrMoreHops,
		SanctionsRiskRulePathToDelisted,
		SanctionsRiskRuleSmallInbound,
	}
	if len(SanctionsRiskRuleLevels) != len(rules) {
		t.Fatalf("the table has %d rows, want %d", len(SanctionsRiskRuleLevels), len(rules))
	}
	for _, rule := range rules {
		level, ok := SanctionsRiskRuleLevels[rule]
		if !ok {
			t.Fatalf("rule %q has no level", rule)
		}
		if _, alertable := level.AlertSeverity(); !alertable {
			t.Fatalf("rule %q has level %q, which never alerts", rule, level)
		}
	}
}

func TestIsSmallSanctionsRiskAmount(t *testing.T) {
	t.Parallel()

	const usdc = "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"
	tests := []struct {
		name   string
		amount *ExposureTokenAmount
		want   bool
	}{
		{name: "unknown amount", amount: nil, want: false},
		{name: "below", amount: &ExposureTokenAmount{TokenSymbol: "ETH", Amount: "0.1"}, want: true},
		{name: "at the small amount", amount: &ExposureTokenAmount{TokenSymbol: "ETH", Amount: "0.2"}, want: true},
		{name: "just above", amount: &ExposureTokenAmount{TokenSymbol: "ETH", Amount: "0.200000000000000001"}, want: false},
		{name: "nothing at all", amount: &ExposureTokenAmount{TokenSymbol: "eth", Amount: "0"}, want: true},
		{name: "stablecoin by contract", amount: &ExposureTokenAmount{TokenAddress: usdc, TokenSymbol: "USDC", Amount: "1000"}, want: true},
		{name: "stablecoin above", amount: &ExposureTokenAmount{TokenAddress: usdc, TokenSymbol: "USDC", Amount: "1000.01"}, want: false},
		{name: "contract address in mixed case", amount: &ExposureTokenAmount{TokenAddress: "0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48", TokenSymbol: "USDC", Amount: "5"}, want: true},
		{name: "a token that only shares the symbol", amount: &ExposureTokenAmount{TokenAddress: "0x00000000000000000000000000000000000000aa", TokenSymbol: "USDC", Amount: "5"}, want: false},
		{name: "a token named like the native asset", amount: &ExposureTokenAmount{TokenAddress: "0x00000000000000000000000000000000000000bb", TokenSymbol: "ETH", Amount: "0.1"}, want: false},
		{name: "another native asset", amount: &ExposureTokenAmount{TokenSymbol: "MATIC", Amount: "0.1"}, want: false},
		{name: "not a number", amount: &ExposureTokenAmount{TokenSymbol: "ETH", Amount: "a little"}, want: false},
	}
	for _, test := range tests {
		if got := IsSmallSanctionsRiskAmount(test.amount); got != test.want {
			t.Errorf("%s: small = %v, want %v", test.name, got, test.want)
		}
	}

	for key, limit := range SanctionsRiskSmallAmounts {
		if _, ok := parseExposureAmount(limit); !ok {
			t.Errorf("the small amount for %q is %q, not a number", key, limit)
		}
		if key != exposureTokenKey(key, "") && key != "native:ETH" {
			t.Errorf("%q is not a token key: contract addresses are lowercase", key)
		}
	}
}

func TestAssessSanctionsRiskReasonsCarryTheirEvidence(t *testing.T) {
	t.Parallel()

	listedOn := day(100)
	direct := []SanctionedAddress{riskRow("subject", &listedOn, true)}
	finding := riskFinding(ExposureDirectionOutbound, "s", 2, 150, riskRow("s", &listedOn, false))

	assessment := AssessSanctionsRisk("subject", direct, []ExposureFinding{finding}, nil)
	if len(assessment.Reasons) != 2 {
		t.Fatalf("reasons = %d, want 2", len(assessment.Reasons))
	}

	// Same level (medium): ordered by key, so the outbound path comes first.
	path, self := assessment.Reasons[0], assessment.Reasons[1]
	if path.Key() != "outbound:s" || path.Finding == nil || path.Finding.Hops != 2 || path.SanctionedAddress != "s" || len(path.Matches) != 1 {
		t.Fatalf("path reason = %+v", path)
	}
	if self.Key() != "self:subject" || self.Finding != nil || self.SanctionedAddress != "subject" || len(self.Matches) != 1 {
		t.Fatalf("self reason = %+v", self)
	}
	if want := []string{"outbound:s", "self:subject"}; !reflect.DeepEqual(assessment.ReasonKeys(), want) {
		t.Fatalf("keys = %v, want %v", assessment.ReasonKeys(), want)
	}
}

func TestSanctionsRiskAssessmentSummary(t *testing.T) {
	t.Parallel()

	listedOn := day(100)
	second := riskRow("s", &listedOn, false)
	second.EntityUID, second.EntityName = "uid-2", "Another Entity"
	finding := ExposureFinding{
		Direction: ExposureDirectionInbound,
		Address:   "s",
		Hops:      2,
		Path:      []Transfer{transfer("s", "a", 150), transfer("a", "subject", 160)},
		Matches:   []SanctionedAddress{riskRow("s", &listedOn, false), second, riskRow("s", &listedOn, false)},
		MaxAmount: &ExposureTokenAmount{TokenSymbol: "ETH", Amount: "3.5"},
	}

	summary := AssessSanctionsRisk("subject", []SanctionedAddress{riskRow("subject", &listedOn, false)}, []ExposureFinding{finding}, nil).Summary()
	want := []SanctionsRiskReasonSummary{
		{
			Rule: SanctionsRiskRuleListed, Level: SanctionsRiskCritical, Side: "self",
			SanctionedAddress: "subject", EntityNames: []string{"Entity subject"}, TxHashes: []string{},
		},
		{
			Rule: SanctionsRiskRuleTwoHops, Level: SanctionsRiskMedium, Side: "inbound", Hops: 2,
			SanctionedAddress: "s", EntityNames: []string{"Another Entity", "Entity s"},
			TxHashes:  []string{"0xs-a-150", "0xa-subject-160"},
			MaxAmount: &ExposureTokenAmount{TokenSymbol: "ETH", Amount: "3.5"},
		},
	}
	if !reflect.DeepEqual(summary, want) {
		t.Fatalf("summary = %+v, want %+v", summary, want)
	}
	if empty := (SanctionsRiskAssessment{}).Summary(); empty == nil || len(empty) != 0 {
		t.Fatalf("an empty assessment should summarise to an empty list, got %v", empty)
	}
}

func TestAssessSanctionsRiskIncomplete(t *testing.T) {
	t.Parallel()

	whole := ExposureCoverage{Direction: ExposureDirectionInbound, StoppedAtServices: []ExposureServiceStop{{Address: "e", EntityType: "exchange"}}}
	cut := ExposureCoverage{Direction: ExposureDirectionOutbound, Truncated: true, TruncationReasons: []string{ExposureTruncatedAddressBudget}}

	if AssessSanctionsRisk("subject", nil, nil, []ExposureCoverage{whole}).Incomplete {
		t.Fatal("stopping at a service is the rule working, not an incomplete trace")
	}
	assessment := AssessSanctionsRisk("subject", nil, nil, []ExposureCoverage{whole, cut})
	if !assessment.Incomplete || assessment.Level != SanctionsRiskNone {
		t.Fatalf("assessment = %+v, want none and incomplete", assessment)
	}
}

func TestCompareSanctionsRiskLevel(t *testing.T) {
	t.Parallel()

	ordered := []SanctionsRiskLevel{SanctionsRiskNone, SanctionsRiskLow, SanctionsRiskMedium, SanctionsRiskHigh, SanctionsRiskCritical}
	for index := 1; index < len(ordered); index++ {
		if CompareSanctionsRiskLevel(ordered[index], ordered[index-1]) <= 0 {
			t.Fatalf("%q should be above %q", ordered[index], ordered[index-1])
		}
		if CompareSanctionsRiskLevel(ordered[index-1], ordered[index]) >= 0 {
			t.Fatalf("%q should be below %q", ordered[index-1], ordered[index])
		}
	}
	if CompareSanctionsRiskLevel(SanctionsRiskHigh, SanctionsRiskHigh) != 0 {
		t.Fatal("equal levels should compare equal")
	}
	if _, alertable := SanctionsRiskNone.AlertSeverity(); alertable {
		t.Fatal("none must not alert")
	}
	for level, want := range map[SanctionsRiskLevel]AlertSeverity{
		SanctionsRiskLow: AlertSeverityLow, SanctionsRiskMedium: AlertSeverityMedium,
		SanctionsRiskHigh: AlertSeverityHigh, SanctionsRiskCritical: AlertSeverityCritical,
	} {
		if got, alertable := level.AlertSeverity(); !alertable || got != want {
			t.Fatalf("%q maps to %q (%v), want %q", level, got, alertable, want)
		}
	}
}

func TestCompareSanctionsRisk(t *testing.T) {
	t.Parallel()

	listedOn := day(100)
	near := riskFinding(ExposureDirectionOutbound, "near", 1, 150, riskRow("near", &listedOn, false))
	far := riskFinding(ExposureDirectionInbound, "far", 3, 150, riskRow("far", &listedOn, false))
	nearDelisted := riskFinding(ExposureDirectionOutbound, "near", 1, 150, riskRow("near", &listedOn, true))

	tests := []struct {
		name         string
		previous     *SanctionsRiskSnapshot
		findings     []ExposureFinding
		wantRaised   bool
		wantNew      []string
		wantRevision int
	}{
		{
			name:         "first assessment without findings",
			wantNew:      []string{},
			wantRevision: 0,
		},
		{
			name:         "first assessment with a finding",
			findings:     []ExposureFinding{near},
			wantRaised:   true,
			wantNew:      []string{"outbound:near"},
			wantRevision: 1,
		},
		{
			name:         "the same assessment again",
			previous:     &SanctionsRiskSnapshot{Level: SanctionsRiskHigh, ReasonKeys: []string{"outbound:near"}, Revision: 1},
			findings:     []ExposureFinding{near},
			wantNew:      []string{},
			wantRevision: 1,
		},
		{
			name:         "a new sanctioned address at a lower level is still news",
			previous:     &SanctionsRiskSnapshot{Level: SanctionsRiskHigh, ReasonKeys: []string{"outbound:near"}, Revision: 1},
			findings:     []ExposureFinding{near, far},
			wantNew:      []string{"inbound:far"},
			wantRevision: 2,
		},
		{
			name:         "the level went up for a known address",
			previous:     &SanctionsRiskSnapshot{Level: SanctionsRiskLow, ReasonKeys: []string{"outbound:near"}, Revision: 4},
			findings:     []ExposureFinding{near},
			wantRaised:   true,
			wantNew:      []string{},
			wantRevision: 5,
		},
		{
			name:         "a delisting lowers the level without a new revision",
			previous:     &SanctionsRiskSnapshot{Level: SanctionsRiskHigh, ReasonKeys: []string{"outbound:near"}, Revision: 2},
			findings:     []ExposureFinding{nearDelisted},
			wantNew:      []string{},
			wantRevision: 2,
		},
		{
			name:         "a reason that went away is not news",
			previous:     &SanctionsRiskSnapshot{Level: SanctionsRiskHigh, ReasonKeys: []string{"inbound:far", "outbound:near"}, Revision: 2},
			findings:     []ExposureFinding{near},
			wantNew:      []string{},
			wantRevision: 2,
		},
		{
			name:         "listed again after a delisting",
			previous:     &SanctionsRiskSnapshot{Level: SanctionsRiskLow, ReasonKeys: []string{"outbound:near"}, Revision: 2},
			findings:     []ExposureFinding{near},
			wantRaised:   true,
			wantNew:      []string{},
			wantRevision: 3,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			change := CompareSanctionsRisk(test.previous, AssessSanctionsRisk("subject", nil, test.findings, nil))
			if change.Raised != test.wantRaised || !reflect.DeepEqual(change.NewReasonKeys, test.wantNew) || change.Revision != test.wantRevision {
				t.Fatalf("change = %+v, want raised=%v new=%v revision=%d", change, test.wantRaised, test.wantNew, test.wantRevision)
			}
			if change.Newsworthy() != (test.wantRaised || len(test.wantNew) > 0) {
				t.Fatalf("newsworthy = %v", change.Newsworthy())
			}
		})
	}
}

// memoryExposureSource serves a fixed graph the way a store would: per
// frontier address, the transfers within the bound.
type memoryExposureSource struct {
	transfers   []Transfer
	sanctioned  map[string][]SanctionedAddress
	entityTypes map[string][]string
	failOn      string
	calls       []string
	limits      []int
}

var errMemoryExposureSource = errors.New("storage failed")

func (m *memoryExposureSource) ExposureTransfers(_ context.Context, direction ExposureDirection, frontier []ExposureFrontierEntry, limit int) ([]Transfer, error) {
	m.calls = append(m.calls, "transfers")
	m.limits = append(m.limits, limit)
	if m.failOn == "transfers" {
		return nil, errMemoryExposureSource
	}
	var found []Transfer
	for _, entry := range frontier {
		for _, candidate := range m.transfers {
			near, _ := transferEnds(direction, candidate)
			if near != entry.Address {
				continue
			}
			if !entry.Bound.IsZero() {
				if direction == ExposureDirectionInbound && candidate.ObservedAt.After(entry.Bound) {
					continue
				}
				if direction == ExposureDirectionOutbound && candidate.ObservedAt.Before(entry.Bound) {
					continue
				}
			}
			found = append(found, candidate)
		}
	}
	return found, nil
}

func (m *memoryExposureSource) SanctionedAddresses(_ context.Context, addresses []string) (map[string][]SanctionedAddress, error) {
	m.calls = append(m.calls, "sanctioned")
	if m.failOn == "sanctioned" {
		return nil, errMemoryExposureSource
	}
	found := map[string][]SanctionedAddress{}
	for _, address := range addresses {
		if rows, ok := m.sanctioned[address]; ok {
			found[address] = rows
		}
	}
	return found, nil
}

func (m *memoryExposureSource) AddressEntityTypes(_ context.Context, addresses []string) (map[string][]string, error) {
	m.calls = append(m.calls, "entity_types")
	if m.failOn == "entity_types" {
		return nil, errMemoryExposureSource
	}
	found := map[string][]string{}
	for _, address := range addresses {
		if entityTypes, ok := m.entityTypes[address]; ok {
			found[address] = entityTypes
		}
	}
	return found, nil
}

func TestRunExposureTraceReadsThreeTimesPerHop(t *testing.T) {
	t.Parallel()

	source := &memoryExposureSource{
		transfers: []Transfer{
			transfer("s", "a", 3),
			transfer("a", "x", 5),
			transfer("e", "x", 6),
			transfer("s", "e", 1),
		},
		sanctioned:  listed("s"),
		entityTypes: map[string][]string{"e": {"exchange"}},
	}

	trace, err := RunExposureTrace(context.Background(), source, "x", ExposureDirectionInbound, ExposureLimits{MaxHops: 2})
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	findings := trace.Findings()
	if len(findings) != 1 || pathString(findings[0].Path) != "s>a>x" {
		t.Fatalf("findings = %+v, want the path through a and not the one through the exchange", findings)
	}
	wantCalls := []string{"transfers", "sanctioned", "entity_types", "transfers", "sanctioned", "entity_types"}
	if !reflect.DeepEqual(source.calls, wantCalls) {
		t.Fatalf("calls = %v, want %v", source.calls, wantCalls)
	}
	for _, limit := range source.limits {
		if limit != DefaultExposureLimits().MaxTransfersPerAddress+1 {
			t.Fatalf("read limit = %d, want one more than the per-address limit", limit)
		}
	}
	if stops := trace.Coverage().StoppedAtServices; len(stops) != 1 || stops[0].Address != "e" {
		t.Fatalf("stopped at = %+v, want the exchange", stops)
	}
}

func TestRunExposureTraceStopsOnErrors(t *testing.T) {
	t.Parallel()

	for _, failOn := range []string{"transfers", "sanctioned", "entity_types"} {
		source := &memoryExposureSource{transfers: []Transfer{transfer("a", "x", 5)}, failOn: failOn}
		trace, err := RunExposureTrace(context.Background(), source, "x", ExposureDirectionInbound, ExposureLimits{})
		if !errors.Is(err, errMemoryExposureSource) || trace != nil {
			t.Fatalf("fail on %s: trace = %v, err = %v; want no trace and the storage error", failOn, trace, err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	source := &memoryExposureSource{transfers: []Transfer{transfer("a", "x", 5)}}
	if _, err := RunExposureTrace(ctx, source, "x", ExposureDirectionInbound, ExposureLimits{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(source.calls) != 0 {
		t.Fatalf("a cancelled trace read %v", source.calls)
	}
}
