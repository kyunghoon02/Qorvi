package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/qorvi/qorvi/apps/api/internal/repository"
	"github.com/qorvi/qorvi/packages/db"
	"github.com/qorvi/qorvi/packages/domain"
)

const (
	// MaxScreeningBatchSize bounds one request so its cost stays predictable.
	MaxScreeningBatchSize = 100

	maxScreeningAddressLength  = 128
	defaultScreeningStaleAfter = 72 * time.Hour
)

const (
	// ScreeningStatusListed: the address is on the stored publication.
	ScreeningStatusListed = "listed"
	// ScreeningStatusDelisted: the address was on an earlier publication and
	// has since been removed.
	ScreeningStatusDelisted = "delisted"
	// ScreeningStatusNotListed: the address was never seen on the list. It says
	// nothing about who controls the address or where its funds came from.
	ScreeningStatusNotListed = "not_listed"
)

var (
	// ErrScreeningInvalidRequest wraps every problem with the caller's input.
	ErrScreeningInvalidRequest = errors.New("invalid screening request")
	// ErrScreeningUnavailable means there is no stored list to screen against.
	// Answering "not listed" without a list would be a false all-clear.
	ErrScreeningUnavailable = errors.New("sanctions list is not available")
)

type ScreeningMatch struct {
	ListSource       string   `json:"listSource"`
	EntityUID        string   `json:"entityUid"`
	EntityName       string   `json:"entityName"`
	EntityType       string   `json:"entityType"`
	Programs         []string `json:"programs"`
	ListedOn         string   `json:"listedOn,omitempty"`
	AssetSymbol      string   `json:"assetSymbol"`
	PublishedAddress string   `json:"publishedAddress"`
	Active           bool     `json:"active"`
	FirstSeenAt      string   `json:"firstSeenAt"`
	RemovedAt        string   `json:"removedAt,omitempty"`
}

type ScreeningResult struct {
	Address           string           `json:"address"`
	NormalizedAddress string           `json:"normalizedAddress"`
	AddressFamily     string           `json:"addressFamily"`
	Status            string           `json:"status"`
	Matches           []ScreeningMatch `json:"matches"`
}

// ScreeningListInfo tells the caller how current the answer is.
type ScreeningListInfo struct {
	Source          string `json:"source"`
	PublishedOn     string `json:"publishedOn"`
	LastSyncedAt    string `json:"lastSyncedAt"`
	LastChangedAt   string `json:"lastChangedAt,omitempty"`
	ActiveAddresses int    `json:"activeAddresses"`
	// Stale is true when the last successful sync is older than expected, which
	// means newer designations may be missing.
	Stale bool `json:"stale"`
}

type ScreeningResponse struct {
	List    ScreeningListInfo `json:"list"`
	Results []ScreeningResult `json:"results"`
}

type SanctionsScreeningService struct {
	repo       repository.SanctionsScreeningRepository
	Now        func() time.Time
	StaleAfter time.Duration
}

func NewSanctionsScreeningService(repo repository.SanctionsScreeningRepository) *SanctionsScreeningService {
	return &SanctionsScreeningService{repo: repo, Now: time.Now, StaleAfter: defaultScreeningStaleAfter}
}

// ScreenAddresses checks each address against the stored sanctions list and
// returns one result per input, in input order.
func (s *SanctionsScreeningService) ScreenAddresses(ctx context.Context, addresses []string) (ScreeningResponse, error) {
	response, _, err := s.screen(ctx, addresses)
	return response, err
}

// screen is ScreenAddresses that also hands back the stored rows behind the
// results, grouped by normalized address, for callers that apply rules to
// them.
func (s *SanctionsScreeningService) screen(ctx context.Context, addresses []string) (ScreeningResponse, map[string][]domain.SanctionedAddress, error) {
	if s == nil || s.repo == nil {
		return ScreeningResponse{}, nil, ErrScreeningUnavailable
	}
	if len(addresses) == 0 {
		return ScreeningResponse{}, nil, fmt.Errorf("%w: at least one address is required", ErrScreeningInvalidRequest)
	}
	if len(addresses) > MaxScreeningBatchSize {
		return ScreeningResponse{}, nil, fmt.Errorf("%w: at most %d addresses per request", ErrScreeningInvalidRequest, MaxScreeningBatchSize)
	}

	results := make([]ScreeningResult, 0, len(addresses))
	lookupKeys := make([]string, 0, len(addresses))
	seen := make(map[string]struct{}, len(addresses))
	for index, raw := range addresses {
		trimmed, err := validateScreeningAddress(raw)
		if err != nil {
			return ScreeningResponse{}, nil, fmt.Errorf("%w: address %d %s", ErrScreeningInvalidRequest, index+1, err.Error())
		}
		key, family := domain.NormalizeScreeningAddress(trimmed)
		results = append(results, ScreeningResult{
			Address:           trimmed,
			NormalizedAddress: key,
			AddressFamily:     string(family),
			Status:            ScreeningStatusNotListed,
			Matches:           []ScreeningMatch{},
		})
		if _, duplicate := seen[key]; !duplicate {
			seen[key] = struct{}{}
			lookupKeys = append(lookupKeys, key)
		}
	}

	state, err := s.repo.ReadSanctionsListState(ctx, domain.SanctionsListOFACSDN)
	if err != nil {
		if errors.Is(err, db.ErrSanctionsListNotSynced) {
			return ScreeningResponse{}, nil, ErrScreeningUnavailable
		}
		return ScreeningResponse{}, nil, err
	}

	rowsByAddress, err := s.FindListedAddresses(ctx, lookupKeys)
	if err != nil {
		return ScreeningResponse{}, nil, err
	}

	for index := range results {
		for _, row := range rowsByAddress[results[index].NormalizedAddress] {
			results[index].Matches = append(results[index].Matches, toScreeningMatch(row))
			switch {
			case row.Active():
				results[index].Status = ScreeningStatusListed
			case results[index].Status == ScreeningStatusNotListed:
				results[index].Status = ScreeningStatusDelisted
			}
		}
	}

	return ScreeningResponse{
		List:    s.toScreeningListInfo(state),
		Results: results,
	}, rowsByAddress, nil
}

// FindListedAddresses returns the stored rows, active and removed, for
// addresses that are already normalized, grouped by address. Addresses that
// were never on the list are absent from the result.
func (s *SanctionsScreeningService) FindListedAddresses(ctx context.Context, normalized []string) (map[string][]domain.SanctionedAddress, error) {
	if s == nil || s.repo == nil {
		return nil, ErrScreeningUnavailable
	}
	rowsByAddress := make(map[string][]domain.SanctionedAddress)
	if len(normalized) == 0 {
		return rowsByAddress, nil
	}

	rows, err := s.repo.FindSanctionedAddresses(ctx, normalized)
	if err != nil {
		if errors.Is(err, db.ErrSanctionsListNotSynced) {
			return nil, ErrScreeningUnavailable
		}
		return nil, err
	}
	for _, row := range rows {
		rowsByAddress[row.Address] = append(rowsByAddress[row.Address], row)
	}
	return rowsByAddress, nil
}

// validateScreeningAddress rejects input that cannot be an address. It also
// rejects a 0x string that is not exactly 20 bytes: looked up as-is it would
// match nothing, and a typo would come back looking like a clean result.
func validateScreeningAddress(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("is empty")
	}
	if len(trimmed) > maxScreeningAddressLength {
		return "", fmt.Errorf("is longer than %d characters", maxScreeningAddressLength)
	}
	for _, character := range trimmed {
		if unicode.IsSpace(character) || unicode.IsControl(character) {
			return "", errors.New("contains whitespace or control characters")
		}
	}
	if strings.HasPrefix(trimmed, "0x") || strings.HasPrefix(trimmed, "0X") {
		if _, family := domain.NormalizeScreeningAddress(trimmed); family != domain.AddressFamilyEVM {
			return "", errors.New("starts with 0x but is not a 20-byte hex address")
		}
	}
	return trimmed, nil
}

func toScreeningMatch(row domain.SanctionedAddress) ScreeningMatch {
	match := ScreeningMatch{
		ListSource:       row.ListSource,
		EntityUID:        row.EntityUID,
		EntityName:       row.EntityName,
		EntityType:       row.EntityType,
		Programs:         append([]string{}, row.Programs...),
		AssetSymbol:      row.AssetSymbol,
		PublishedAddress: row.AddressRaw,
		Active:           row.Active(),
		FirstSeenAt:      row.FirstSeenAt.UTC().Format(time.RFC3339),
	}
	if row.ListedOn != nil {
		match.ListedOn = row.ListedOn.UTC().Format(time.DateOnly)
	}
	if row.RemovedAt != nil {
		match.RemovedAt = row.RemovedAt.UTC().Format(time.RFC3339)
	}
	return match
}

func (s *SanctionsScreeningService) toScreeningListInfo(state domain.SanctionsListState) ScreeningListInfo {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	staleAfter := s.StaleAfter
	if staleAfter <= 0 {
		staleAfter = defaultScreeningStaleAfter
	}

	info := ScreeningListInfo{
		Source:          state.ListSource,
		PublishedOn:     state.PublishedOn.UTC().Format(time.DateOnly),
		LastSyncedAt:    state.LastSyncedAt.UTC().Format(time.RFC3339),
		ActiveAddresses: state.ActiveAddresses,
		Stale:           now().Sub(state.LastSyncedAt) > staleAfter,
	}
	if state.LastChangedAt != nil {
		info.LastChangedAt = state.LastChangedAt.UTC().Format(time.RFC3339)
	}
	return info
}
