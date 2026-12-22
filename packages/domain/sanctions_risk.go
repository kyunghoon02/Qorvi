package domain

import (
	"sort"
	"strings"
)

// SanctionsRiskLevel sums up how an address relates to the sanctions list.
// The levels and the rules behind them are this project's own; they are not a
// regulatory standard.
type SanctionsRiskLevel string

const (
	SanctionsRiskNone     SanctionsRiskLevel = "none"
	SanctionsRiskLow      SanctionsRiskLevel = "low"
	SanctionsRiskMedium   SanctionsRiskLevel = "medium"
	SanctionsRiskHigh     SanctionsRiskLevel = "high"
	SanctionsRiskCritical SanctionsRiskLevel = "critical"
)

// SanctionsRiskRule names one row of the rule table.
type SanctionsRiskRule string

const (
	// The address itself is on the current list.
	SanctionsRiskRuleListed SanctionsRiskRule = "listed"
	// The address itself was on the list and has been removed.
	SanctionsRiskRuleDelisted SanctionsRiskRule = "delisted"
	// The address transferred directly with a listed address, on or after the
	// day that address was listed, or the listing date is unknown.
	SanctionsRiskRuleDirectTransfer SanctionsRiskRule = "direct_transfer_with_listed"
	// The address transferred directly with a listed address before it was
	// listed.
	SanctionsRiskRuleDirectTransferBeforeListing SanctionsRiskRule = "direct_transfer_before_listing"
	// A listed address is two transfers away.
	SanctionsRiskRuleTwoHops SanctionsRiskRule = "two_hops_from_listed"
	// A listed address is three or more transfers away.
	SanctionsRiskRuleThreeOrMoreHops SanctionsRiskRule = "three_or_more_hops_from_listed"
	// A path leads to an address that has been removed from the list.
	SanctionsRiskRulePathToDelisted SanctionsRiskRule = "path_to_delisted"
	// A listed address is a source of the address's funds, at any distance,
	// and no more than a small amount can have arrived from it. Anyone can
	// send a little to any address, and the receiver cannot refuse it.
	SanctionsRiskRuleSmallInbound SanctionsRiskRule = "small_inbound_from_listed"
)

// SanctionsRiskRuleLevels is the rule table: the level each rule contributes.
// An assessment's level is the highest level among the rules that applied.
var SanctionsRiskRuleLevels = map[SanctionsRiskRule]SanctionsRiskLevel{
	SanctionsRiskRuleListed:                      SanctionsRiskCritical,
	SanctionsRiskRuleDirectTransfer:              SanctionsRiskHigh,
	SanctionsRiskRuleDelisted:                    SanctionsRiskMedium,
	SanctionsRiskRuleDirectTransferBeforeListing: SanctionsRiskMedium,
	SanctionsRiskRuleTwoHops:                     SanctionsRiskMedium,
	SanctionsRiskRuleThreeOrMoreHops:             SanctionsRiskLow,
	SanctionsRiskRulePathToDelisted:              SanctionsRiskLow,
	SanctionsRiskRuleSmallInbound:                SanctionsRiskLow,
}

// SanctionsRiskSmallAmounts says what counts as a small amount, by token key
// (see ExposureTokenAmount.TokenKey). An amount at or below the value is
// small. A token that is not here has no small amount.
//
// The values are this project's own choice, not a regulatory threshold. A
// small transfer from a listed address is still a transfer from a listed
// address, which is why a small amount lowers the level of a reason and never
// removes the reason. 1,000 is borrowed from the amount above which the FATF
// travel rule asks for originator and beneficiary information, in USD or EUR,
// and is used for the two tokens here that are issued one to one against the
// dollar. This service has no price data, so the amount for ETH is a fixed
// number of ETH and not a dollar value.
var SanctionsRiskSmallAmounts = map[string]string{
	"native:ETH": "0.2",
	// USDT and USDC on Ethereum mainnet.
	"0xdac17f958d2ee523a2206206994597c13d831ec7": "1000",
	"0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48": "1000",
}

// IsSmallSanctionsRiskAmount reports whether an amount is known and small.
// An unknown amount is never small: the lower level needs evidence.
func IsSmallSanctionsRiskAmount(amount *ExposureTokenAmount) bool {
	if amount == nil {
		return false
	}
	limit, listed := SanctionsRiskSmallAmounts[amount.TokenKey()]
	if !listed {
		return false
	}
	order, ok := CompareExposureAmounts(amount.Amount, limit)
	return ok && order <= 0
}

// SanctionsRiskSubjectSelf is the direction of a reason about the address
// itself, as opposed to a path in or out of it.
const SanctionsRiskSubjectSelf = "self"

// SanctionsRiskReason is one rule that applied, with what made it apply.
type SanctionsRiskReason struct {
	Rule  SanctionsRiskRule
	Level SanctionsRiskLevel
	// SanctionedAddress is the listed (or delisted) address the reason is
	// about. For the rules about the address itself it is that address.
	SanctionedAddress string
	Matches           []SanctionedAddress
	// Finding is the path behind a reason that came from a trace. It is nil
	// for the rules about the address itself.
	Finding *ExposureFinding
}

// Key identifies what a reason points at: a sanctioned address and the side
// it is on. The rule is left out on purpose, so a shorter path to the same
// address, or its removal from the list, is the same reason at another level.
func (r SanctionsRiskReason) Key() string {
	side := SanctionsRiskSubjectSelf
	if r.Finding != nil {
		side = string(r.Finding.Direction)
	}
	return side + ":" + r.SanctionedAddress
}

// SanctionsRiskAssessment is the result of applying the rule table.
type SanctionsRiskAssessment struct {
	Level SanctionsRiskLevel
	// Reasons are ordered from the highest level down.
	Reasons []SanctionsRiskReason
	// Incomplete is true when a limit cut a trace short. The level then
	// reflects only what was looked at, and may be lower than it should be.
	Incomplete bool
}

// ReasonKeys returns the sorted keys of the reasons.
func (a SanctionsRiskAssessment) ReasonKeys() []string {
	keys := make([]string, 0, len(a.Reasons))
	for _, reason := range a.Reasons {
		keys = append(keys, reason.Key())
	}
	sort.Strings(keys)
	return keys
}

// AssessSanctionsRisk applies the rule table to what is known about one
// address: its own rows on the list, the paths a trace found, and how far the
// trace looked.
func AssessSanctionsRisk(address string, direct []SanctionedAddress, findings []ExposureFinding, coverage []ExposureCoverage) SanctionsRiskAssessment {
	assessment := SanctionsRiskAssessment{Level: SanctionsRiskNone, Reasons: []SanctionsRiskReason{}}

	if len(direct) > 0 {
		rule := SanctionsRiskRuleDelisted
		for _, row := range direct {
			if row.Active() {
				rule = SanctionsRiskRuleListed
				break
			}
		}
		assessment.Reasons = append(assessment.Reasons, SanctionsRiskReason{
			Rule:              rule,
			Level:             SanctionsRiskRuleLevels[rule],
			SanctionedAddress: address,
			Matches:           append([]SanctionedAddress(nil), direct...),
		})
	}

	for index := range findings {
		finding := findings[index]
		rule := exposureFindingRiskRule(finding)
		assessment.Reasons = append(assessment.Reasons, SanctionsRiskReason{
			Rule:              rule,
			Level:             SanctionsRiskRuleLevels[rule],
			SanctionedAddress: finding.Address,
			Matches:           finding.Matches,
			Finding:           &finding,
		})
	}

	sort.SliceStable(assessment.Reasons, func(i, j int) bool {
		left, right := assessment.Reasons[i], assessment.Reasons[j]
		if order := CompareSanctionsRiskLevel(left.Level, right.Level); order != 0 {
			return order > 0
		}
		return left.Key() < right.Key()
	})
	if len(assessment.Reasons) > 0 {
		assessment.Level = assessment.Reasons[0].Level
	}

	for _, direction := range coverage {
		if direction.Truncated {
			assessment.Incomplete = true
		}
	}
	return assessment
}

func exposureFindingRiskRule(finding ExposureFinding) SanctionsRiskRule {
	if !finding.Active() {
		return SanctionsRiskRulePathToDelisted
	}
	// Only what came in can be small. A transfer out is the address's own
	// act, however little it sent.
	if finding.Direction == ExposureDirectionInbound && IsSmallSanctionsRiskAmount(finding.MaxAmount) {
		return SanctionsRiskRuleSmallInbound
	}
	switch {
	case finding.Hops <= 1:
		// An unknown listing date is treated like a transfer after listing:
		// the lower level needs evidence that the transfer came first.
		if after := finding.AfterListing(); after != nil && !*after {
			return SanctionsRiskRuleDirectTransferBeforeListing
		}
		return SanctionsRiskRuleDirectTransfer
	case finding.Hops == 2:
		return SanctionsRiskRuleTwoHops
	default:
		return SanctionsRiskRuleThreeOrMoreHops
	}
}

// CompareSanctionsRiskLevel is negative when left is lower than right, zero
// when equal and positive when higher.
func CompareSanctionsRiskLevel(left SanctionsRiskLevel, right SanctionsRiskLevel) int {
	return sanctionsRiskRank(left) - sanctionsRiskRank(right)
}

func sanctionsRiskRank(level SanctionsRiskLevel) int {
	switch SanctionsRiskLevel(strings.ToLower(strings.TrimSpace(string(level)))) {
	case SanctionsRiskLow:
		return 1
	case SanctionsRiskMedium:
		return 2
	case SanctionsRiskHigh:
		return 3
	case SanctionsRiskCritical:
		return 4
	default:
		return 0
	}
}

// AlertSeverity maps a level onto the alert pipeline's severities. The second
// value is false for "none", which is not worth an alert.
func (l SanctionsRiskLevel) AlertSeverity() (AlertSeverity, bool) {
	switch l {
	case SanctionsRiskLow:
		return AlertSeverityLow, true
	case SanctionsRiskMedium:
		return AlertSeverityMedium, true
	case SanctionsRiskHigh:
		return AlertSeverityHigh, true
	case SanctionsRiskCritical:
		return AlertSeverityCritical, true
	default:
		return "", false
	}
}

// SanctionsRiskSnapshot is what a scan remembers about an address between
// runs: enough to tell whether the next assessment is news.
type SanctionsRiskSnapshot struct {
	Level      SanctionsRiskLevel
	ReasonKeys []string
	// Revision counts the changes worth telling someone about. Alerts are
	// deduplicated on it, so one change produces one alert per rule however
	// many times the scan runs.
	Revision int
}

// SanctionsRiskChange compares an assessment with the previous snapshot.
type SanctionsRiskChange struct {
	// Raised is true when the level went up.
	Raised bool
	// NewReasonKeys are sanctioned addresses that were not there before.
	NewReasonKeys []string
	// Revision is the revision the new snapshot gets.
	Revision int
}

// Newsworthy reports whether the change should be announced.
func (c SanctionsRiskChange) Newsworthy() bool {
	return c.Raised || len(c.NewReasonKeys) > 0
}

// CompareSanctionsRisk decides whether an assessment is news. It is when the
// level went up or a sanctioned address appeared that the previous snapshot
// did not have. A lower level, or a reason that went away, is recorded
// without a new revision. previous is nil for an address assessed for the
// first time.
func CompareSanctionsRisk(previous *SanctionsRiskSnapshot, current SanctionsRiskAssessment) SanctionsRiskChange {
	change := SanctionsRiskChange{NewReasonKeys: []string{}}

	previousLevel := SanctionsRiskNone
	known := map[string]struct{}{}
	if previous != nil {
		previousLevel = previous.Level
		change.Revision = previous.Revision
		for _, key := range previous.ReasonKeys {
			known[key] = struct{}{}
		}
	}

	change.Raised = CompareSanctionsRiskLevel(current.Level, previousLevel) > 0
	for _, key := range current.ReasonKeys() {
		if _, seen := known[key]; !seen {
			change.NewReasonKeys = append(change.NewReasonKeys, key)
		}
	}
	if change.Newsworthy() {
		change.Revision++
	}
	return change
}

// SanctionsRiskReasonSummary is a reason reduced to what a stored record or
// an alert needs: which rule, about which address, and where to look.
type SanctionsRiskReasonSummary struct {
	Rule  SanctionsRiskRule  `json:"rule"`
	Level SanctionsRiskLevel `json:"level"`
	// Side is "self", "inbound" or "outbound".
	Side              string   `json:"side"`
	Hops              int      `json:"hops"`
	SanctionedAddress string   `json:"sanctionedAddress"`
	EntityNames       []string `json:"entityNames"`
	// TxHashes are the transfers of the path, in the order the value moved.
	TxHashes []string `json:"txHashes"`
	// MaxAmount is the most value that can have moved between the sanctioned
	// address and this one. It is absent when that is not known.
	MaxAmount *ExposureTokenAmount `json:"maxAmount,omitempty"`
}

// Summary returns the reasons in their compact form, in the same order.
func (a SanctionsRiskAssessment) Summary() []SanctionsRiskReasonSummary {
	summaries := make([]SanctionsRiskReasonSummary, 0, len(a.Reasons))
	for _, reason := range a.Reasons {
		summary := SanctionsRiskReasonSummary{
			Rule:              reason.Rule,
			Level:             reason.Level,
			Side:              SanctionsRiskSubjectSelf,
			SanctionedAddress: reason.SanctionedAddress,
			EntityNames:       []string{},
			TxHashes:          []string{},
		}
		seen := map[string]struct{}{}
		for _, match := range reason.Matches {
			name := strings.TrimSpace(match.EntityName)
			if _, duplicate := seen[name]; duplicate || name == "" {
				continue
			}
			seen[name] = struct{}{}
			summary.EntityNames = append(summary.EntityNames, name)
		}
		sort.Strings(summary.EntityNames)
		if reason.Finding != nil {
			summary.Side = string(reason.Finding.Direction)
			summary.Hops = reason.Finding.Hops
			summary.MaxAmount = reason.Finding.MaxAmount
			for _, step := range reason.Finding.Path {
				summary.TxHashes = append(summary.TxHashes, step.TxHash)
			}
		}
		summaries = append(summaries, summary)
	}
	return summaries
}
