package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/qorvi/qorvi/apps/api/internal/repository"
	"github.com/qorvi/qorvi/packages/domain"
)

const (
	// ExposureStatusExposed: a path was found to an address on the current
	// publication of the list.
	ExposureStatusExposed = "exposed"
	// ExposureStatusExposedToDelisted: paths were found only to addresses that
	// have since been removed from the list.
	ExposureStatusExposedToDelisted = "exposed_to_delisted"
	// ExposureStatusNoneFound: no path was found in the transfers this service
	// has stored, within the limits reported in the response. It is not a
	// statement about transfers that were never indexed.
	ExposureStatusNoneFound = "none_found"
)

const (
	ExposureDirectionBoth = "both"
)

// ErrExposureUnavailable means there is no transfer data to trace over.
// Answering "none found" without data would be a false all-clear.
var ErrExposureUnavailable = errors.New("transfer data is not available")

// ExposureRequest asks for a trace from one address.
type ExposureRequest struct {
	Address string
	// MaxHops is the longest path to look for. Zero means the default.
	MaxHops int
	// Direction is "inbound", "outbound" or "both". Empty means both.
	Direction string
}

type ExposureTransfer struct {
	From         string `json:"from"`
	To           string `json:"to"`
	TxHash       string `json:"txHash"`
	ObservedAt   string `json:"observedAt"`
	Amount       string `json:"amount,omitempty"`
	TokenSymbol  string `json:"tokenSymbol,omitempty"`
	TokenAddress string `json:"tokenAddress,omitempty"`
}

// ExposureFinding is one path between the traced address and a sanctioned
// address, with the transfers that make it up.
type ExposureFinding struct {
	// Direction is "inbound" when the sanctioned address is a source of the
	// traced address's funds and "outbound" when it is a destination.
	Direction         string `json:"direction"`
	Hops              int    `json:"hops"`
	SanctionedAddress string `json:"sanctionedAddress"`
	// Status is "listed" or "delisted", as in screening.
	Status string `json:"status"`
	// AfterListing says whether the transfer that touches the sanctioned
	// address happened on or after the day it was listed. It is absent when
	// the listing date is unknown.
	AfterListing *bool            `json:"afterListing,omitempty"`
	Matches      []ScreeningMatch `json:"matches"`
	// Path lists the transfers in the order the value moved.
	Path []ExposureTransfer `json:"path"`
}

type ExposureServiceStop struct {
	Address    string `json:"address"`
	EntityType string `json:"entityType"`
}

// ExposureCoverage says how far one direction of the trace looked.
type ExposureCoverage struct {
	Direction         string `json:"direction"`
	HopsSearched      int    `json:"hopsSearched"`
	AddressesVisited  int    `json:"addressesVisited"`
	TransfersExamined int    `json:"transfersExamined"`
	// StoppedAtServices are addresses the trace reached and did not follow
	// because they belong to an exchange, bridge or similar pooled service.
	StoppedAtServices []ExposureServiceStop `json:"stoppedAtServices"`
	// SkippedHighActivity are addresses with more transfers than the
	// per-address limit; the trace did not follow them.
	SkippedHighActivity []string `json:"skippedHighActivity"`
	// Truncated is true when a limit cut the trace short. A "none_found"
	// result with Truncated set covers less than was asked for.
	Truncated         bool     `json:"truncated"`
	TruncationReasons []string `json:"truncationReasons"`
}

type ExposureLimits struct {
	MaxHops                int `json:"maxHops"`
	MaxTransfersPerAddress int `json:"maxTransfersPerAddress"`
	MaxAddresses           int `json:"maxAddresses"`
}

type ExposureDirect struct {
	Status  string           `json:"status"`
	Matches []ScreeningMatch `json:"matches"`
}

type ExposureResponse struct {
	List              ScreeningListInfo `json:"list"`
	Address           string            `json:"address"`
	NormalizedAddress string            `json:"normalizedAddress"`
	Chain             string            `json:"chain"`
	// Direct is the screening result of the address itself.
	Direct ExposureDirect `json:"direct"`
	// Status sums up the findings.
	Status   string             `json:"status"`
	Findings []ExposureFinding  `json:"findings"`
	Limits   ExposureLimits     `json:"limits"`
	Coverage []ExposureCoverage `json:"coverage"`
}

// ExposureService traces how an address is connected to sanctioned addresses
// through stored transfers.
//
// The rules of a trace live in domain.ExposureTrace. This service does the
// reads the trace asks for, one round per hop, and shapes the result.
type ExposureService struct {
	graph     repository.ExposureGraphRepository
	screening *SanctionsScreeningService
	// Limits overrides the per-address and address budgets. MaxHops here is
	// the default when a request sets none.
	Limits domain.ExposureLimits
}

func NewExposureService(graph repository.ExposureGraphRepository, screening *SanctionsScreeningService) *ExposureService {
	return &ExposureService{graph: graph, screening: screening, Limits: domain.DefaultExposureLimits()}
}

// TraceAddress screens the address itself and then looks for paths to
// sanctioned addresses in the requested directions.
func (s *ExposureService) TraceAddress(ctx context.Context, request ExposureRequest) (ExposureResponse, error) {
	if s == nil || s.graph == nil {
		return ExposureResponse{}, ErrExposureUnavailable
	}
	if s.screening == nil {
		return ExposureResponse{}, ErrScreeningUnavailable
	}

	directions, err := parseExposureDirections(request.Direction)
	if err != nil {
		return ExposureResponse{}, err
	}
	limits := s.Limits
	if request.MaxHops != 0 {
		if request.MaxHops < 1 || request.MaxHops > domain.MaxExposureHops {
			return ExposureResponse{}, fmt.Errorf("%w: maxHops must be between 1 and %d", ErrScreeningInvalidRequest, domain.MaxExposureHops)
		}
		limits.MaxHops = request.MaxHops
	}

	// Screening validates the address, fails when no list is stored, and
	// gives the direct result and the state of the list.
	screened, err := s.screening.ScreenAddresses(ctx, []string{request.Address})
	if err != nil {
		return ExposureResponse{}, err
	}
	direct := screened.Results[0]
	if direct.AddressFamily != string(domain.AddressFamilyEVM) {
		return ExposureResponse{}, fmt.Errorf("%w: exposure tracing supports EVM addresses only", ErrScreeningInvalidRequest)
	}

	response := ExposureResponse{
		List:              screened.List,
		Address:           direct.Address,
		NormalizedAddress: direct.NormalizedAddress,
		Chain:             string(domain.ChainEVM),
		Direct:            ExposureDirect{Status: direct.Status, Matches: direct.Matches},
		Status:            ExposureStatusNoneFound,
		Findings:          []ExposureFinding{},
		Coverage:          make([]ExposureCoverage, 0, len(directions)),
	}

	for _, direction := range directions {
		trace, err := s.runTrace(ctx, direct.NormalizedAddress, direction, limits)
		if err != nil {
			return ExposureResponse{}, err
		}
		applied := trace.Limits()
		response.Limits = ExposureLimits{
			MaxHops:                applied.MaxHops,
			MaxTransfersPerAddress: applied.MaxTransfersPerAddress,
			MaxAddresses:           applied.MaxAddresses,
		}
		for _, finding := range trace.Findings() {
			converted := toExposureFinding(finding)
			response.Findings = append(response.Findings, converted)
			switch {
			case converted.Status == ScreeningStatusListed:
				response.Status = ExposureStatusExposed
			case response.Status == ExposureStatusNoneFound:
				response.Status = ExposureStatusExposedToDelisted
			}
		}
		response.Coverage = append(response.Coverage, toExposureCoverage(trace.Coverage()))
	}

	return response, nil
}

// runTrace feeds one trace until it has nothing left to ask for. Each round
// is three reads: the transfers of the frontier, then the sanctions list and
// the entity types for the addresses at the other end of those transfers.
func (s *ExposureService) runTrace(
	ctx context.Context,
	start string,
	direction domain.ExposureDirection,
	limits domain.ExposureLimits,
) (*domain.ExposureTrace, error) {
	trace := domain.NewExposureTrace(start, direction, limits)
	// One more than the limit, so the trace can tell "at the limit" from
	// "over it".
	readLimit := trace.Limits().MaxTransfersPerAddress + 1

	for {
		frontier := trace.Frontier()
		if len(frontier) == 0 {
			return trace, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		transfers, err := s.graph.ReadExposureTransfers(ctx, domain.ChainEVM, direction, frontier, readLimit)
		if err != nil {
			return nil, exposureReadError(err)
		}
		counterparts := domain.TransferCounterparts(direction, transfers)

		sanctioned, err := s.screening.FindListedAddresses(ctx, counterparts)
		if err != nil {
			return nil, err
		}
		entityTypes, err := s.graph.ReadAddressEntityTypes(ctx, domain.ChainEVM, counterparts)
		if err != nil {
			return nil, exposureReadError(err)
		}

		trace.Advance(domain.ExposureHop{Transfers: transfers, Sanctioned: sanctioned, EntityTypes: entityTypes})
	}
}

func exposureReadError(err error) error {
	if errors.Is(err, repository.ErrExposureGraphUnavailable) {
		return ErrExposureUnavailable
	}
	return err
}

func parseExposureDirections(raw string) ([]domain.ExposureDirection, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", ExposureDirectionBoth:
		return []domain.ExposureDirection{domain.ExposureDirectionInbound, domain.ExposureDirectionOutbound}, nil
	case string(domain.ExposureDirectionInbound):
		return []domain.ExposureDirection{domain.ExposureDirectionInbound}, nil
	case string(domain.ExposureDirectionOutbound):
		return []domain.ExposureDirection{domain.ExposureDirectionOutbound}, nil
	default:
		return nil, fmt.Errorf("%w: direction must be inbound, outbound or both", ErrScreeningInvalidRequest)
	}
}

func toExposureFinding(finding domain.ExposureFinding) ExposureFinding {
	converted := ExposureFinding{
		Direction:         string(finding.Direction),
		Hops:              finding.Hops,
		SanctionedAddress: finding.Address,
		Status:            ScreeningStatusDelisted,
		AfterListing:      finding.AfterListing(),
		Matches:           make([]ScreeningMatch, 0, len(finding.Matches)),
		Path:              make([]ExposureTransfer, 0, len(finding.Path)),
	}
	if finding.Active() {
		converted.Status = ScreeningStatusListed
	}
	for _, match := range finding.Matches {
		converted.Matches = append(converted.Matches, toScreeningMatch(match))
	}
	for _, step := range finding.Path {
		converted.Path = append(converted.Path, ExposureTransfer{
			From:         step.From,
			To:           step.To,
			TxHash:       step.TxHash,
			ObservedAt:   step.ObservedAt.UTC().Format(time.RFC3339),
			Amount:       step.Amount,
			TokenSymbol:  step.TokenSymbol,
			TokenAddress: step.TokenAddress,
		})
	}
	return converted
}

func toExposureCoverage(coverage domain.ExposureCoverage) ExposureCoverage {
	converted := ExposureCoverage{
		Direction:           string(coverage.Direction),
		HopsSearched:        coverage.HopsSearched,
		AddressesVisited:    coverage.AddressesVisited,
		TransfersExamined:   coverage.TransfersExamined,
		StoppedAtServices:   make([]ExposureServiceStop, 0, len(coverage.StoppedAtServices)),
		SkippedHighActivity: append([]string{}, coverage.SkippedHighActivity...),
		Truncated:           coverage.Truncated,
		TruncationReasons:   append([]string{}, coverage.TruncationReasons...),
	}
	for _, stop := range coverage.StoppedAtServices {
		converted.StoppedAtServices = append(converted.StoppedAtServices, ExposureServiceStop{
			Address:    stop.Address,
			EntityType: stop.EntityType,
		})
	}
	return converted
}
