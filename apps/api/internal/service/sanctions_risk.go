package service

import (
	"context"

	"github.com/qorvi/qorvi/packages/domain"
)

// RiskReason is one rule that applied to the address, with its evidence.
type RiskReason struct {
	// Rule is the name of the rule, and Level is what that rule contributes.
	Rule  string `json:"rule"`
	Level string `json:"level"`
	// Side is "self" for a rule about the address itself, otherwise the
	// direction of the path: "inbound" or "outbound".
	Side              string `json:"side"`
	Hops              int    `json:"hops"`
	SanctionedAddress string `json:"sanctionedAddress"`
	// Status is "listed" or "delisted".
	Status       string           `json:"status"`
	AfterListing *bool            `json:"afterListing,omitempty"`
	Matches      []ScreeningMatch `json:"matches"`
	// MaxAmount is the most value that can have moved between the sanctioned
	// address and this one; see ExposureFinding.MaxAmount. The rule
	// "small_inbound_from_listed" applies when it is known and small.
	MaxAmount *ExposureAmount    `json:"maxAmount,omitempty"`
	Path      []ExposureTransfer `json:"path"`
}

// RiskResponse is the sanctions risk assessment of one address.
type RiskResponse struct {
	List              ScreeningListInfo `json:"list"`
	Address           string            `json:"address"`
	NormalizedAddress string            `json:"normalizedAddress"`
	Chain             string            `json:"chain"`
	// Level is the highest level among the reasons: none, low, medium, high
	// or critical. The levels are this project's own rules, not a regulatory
	// rating.
	Level   string       `json:"level"`
	Reasons []RiskReason `json:"reasons"`
	// Incomplete is true when a limit cut a trace short. The level then
	// covers only what was looked at and may be lower than it should be.
	Incomplete bool               `json:"incomplete"`
	Limits     ExposureLimits     `json:"limits"`
	Coverage   []ExposureCoverage `json:"coverage"`
}

// SanctionsRiskService assesses an address with the rule table in
// domain.AssessSanctionsRisk, over the result of an exposure trace.
type SanctionsRiskService struct {
	exposure *ExposureService
}

func NewSanctionsRiskService(exposure *ExposureService) *SanctionsRiskService {
	return &SanctionsRiskService{exposure: exposure}
}

// AssessAddress traces the address like ExposureService.TraceAddress and
// applies the rule table to what the trace found.
func (s *SanctionsRiskService) AssessAddress(ctx context.Context, request ExposureRequest) (RiskResponse, error) {
	if s == nil {
		return RiskResponse{}, ErrExposureUnavailable
	}
	traced, err := s.exposure.trace(ctx, request)
	if err != nil {
		return RiskResponse{}, err
	}

	assessment := domain.AssessSanctionsRisk(traced.direct.NormalizedAddress, traced.directRows, traced.findings, traced.coverage)

	response := RiskResponse{
		List:              traced.list,
		Address:           traced.direct.Address,
		NormalizedAddress: traced.direct.NormalizedAddress,
		Chain:             string(domain.ChainEVM),
		Level:             string(assessment.Level),
		Reasons:           make([]RiskReason, 0, len(assessment.Reasons)),
		Incomplete:        assessment.Incomplete,
		Limits:            toExposureLimits(traced.limits),
		Coverage:          make([]ExposureCoverage, 0, len(traced.coverage)),
	}
	for _, reason := range assessment.Reasons {
		response.Reasons = append(response.Reasons, toRiskReason(reason))
	}
	for _, coverage := range traced.coverage {
		response.Coverage = append(response.Coverage, toExposureCoverage(coverage))
	}
	return response, nil
}

func toRiskReason(reason domain.SanctionsRiskReason) RiskReason {
	converted := RiskReason{
		Rule:              string(reason.Rule),
		Level:             string(reason.Level),
		Side:              domain.SanctionsRiskSubjectSelf,
		SanctionedAddress: reason.SanctionedAddress,
		Status:            ScreeningStatusDelisted,
		Matches:           make([]ScreeningMatch, 0, len(reason.Matches)),
		Path:              []ExposureTransfer{},
	}
	for _, match := range reason.Matches {
		converted.Matches = append(converted.Matches, toScreeningMatch(match))
		if match.Active() {
			converted.Status = ScreeningStatusListed
		}
	}
	if reason.Finding != nil {
		finding := toExposureFinding(*reason.Finding)
		converted.Side = finding.Direction
		converted.Hops = finding.Hops
		converted.AfterListing = finding.AfterListing
		converted.MaxAmount = finding.MaxAmount
		converted.Path = finding.Path
	}
	return converted
}
