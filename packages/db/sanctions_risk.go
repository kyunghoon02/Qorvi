package db

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/qorvi/qorvi/packages/domain"
)

// ExposureTraceSource reads what a trace needs from the stored transfers and
// the stored sanctions list. It is the domain.ExposureSource of this package.
type ExposureTraceSource struct {
	Graph     ExposureGraphReader
	Sanctions SanctionsScreeningReader
	Chain     domain.Chain
}

func (s ExposureTraceSource) ExposureTransfers(
	ctx context.Context,
	direction domain.ExposureDirection,
	frontier []domain.ExposureFrontierEntry,
	limit int,
) ([]domain.Transfer, error) {
	return s.Graph.ReadExposureTransfers(ctx, s.Chain, direction, frontier, limit)
}

func (s ExposureTraceSource) SanctionedAddresses(ctx context.Context, addresses []string) (map[string][]domain.SanctionedAddress, error) {
	grouped := make(map[string][]domain.SanctionedAddress)
	if len(addresses) == 0 {
		return grouped, nil
	}
	rows, err := s.Sanctions.FindSanctionedAddresses(ctx, addresses)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		grouped[row.Address] = append(grouped[row.Address], row)
	}
	return grouped, nil
}

func (s ExposureTraceSource) AddressEntityTypes(ctx context.Context, addresses []string) (map[string][]string, error) {
	return s.Graph.ReadAddressEntityTypes(ctx, s.Chain, addresses)
}

// SanctionsRiskScanTarget is one watchlisted address the risk scan should
// assess, with what the previous scan stored about it.
type SanctionsRiskScanTarget struct {
	// Address is the normalized (lowercase) EVM address.
	Address string
	// ItemKeys are the watchlist item keys that stand for this address, as
	// their owners wrote them. Alert rules are matched on these.
	ItemKeys []string
	// Previous is nil for an address that has not been assessed yet.
	Previous *domain.SanctionsRiskSnapshot
}

// SanctionsRiskRecord is one assessment to store.
type SanctionsRiskRecord struct {
	Chain           domain.Chain
	Address         string
	Assessment      domain.SanctionsRiskAssessment
	Revision        int
	ListPublishedOn time.Time
	AssessedAt      time.Time
}

// SanctionsRiskStore is the risk scan's memory between runs.
type SanctionsRiskStore interface {
	// ListSanctionsRiskScanTargets returns up to limit watchlisted EVM
	// addresses, the ones assessed longest ago (or never) first.
	ListSanctionsRiskScanTargets(ctx context.Context, limit int) ([]SanctionsRiskScanTarget, error)
	SaveSanctionsRiskAssessment(ctx context.Context, record SanctionsRiskRecord) error
}

type PostgresSanctionsRiskStore struct {
	Querier postgresQuerier
	Execer  postgresExecExecer
}

// Watchlist item keys are "<chain>:<address>" with the address as its owner
// typed it. Grouping by the lowercase address assesses an address once even
// when two watchlists spell it differently. Keys that are not a 20-byte hex
// address are left out: a trace cannot say anything about them.
//
// Ordering by assessed_at with never-assessed addresses first makes a limited
// run a fair rotation: every address gets its turn before any gets a second.
// The byte-order collation keeps the order the same on every database.
const listSanctionsRiskScanTargetsSQL = `
WITH items AS (
  SELECT lower(substr(wi.item_key, 5)) AS address,
         array_agg(DISTINCT wi.item_key COLLATE "C" ORDER BY wi.item_key COLLATE "C") AS item_keys
  FROM watchlist_items wi
  WHERE wi.item_type = 'wallet'
    AND wi.item_key ~* '^evm:0x[0-9a-f]{40}$'
  GROUP BY 1
)
SELECT items.address, items.item_keys, ra.level, ra.reason_keys, ra.revision
FROM items
LEFT JOIN sanctions_risk_assessments ra
  ON ra.chain = 'evm'
 AND ra.address = items.address
ORDER BY ra.assessed_at ASC NULLS FIRST, items.address COLLATE "C" ASC
LIMIT $1
`

// level_changed_at moves only when the level does, so the row can answer
// "since when has this address been at this level".
const saveSanctionsRiskAssessmentSQL = `
INSERT INTO sanctions_risk_assessments (
  chain, address, level, reason_keys, reasons, incomplete, revision,
  list_published_on, assessed_at, level_changed_at
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9)
ON CONFLICT (chain, address) DO UPDATE SET
  level = EXCLUDED.level,
  reason_keys = EXCLUDED.reason_keys,
  reasons = EXCLUDED.reasons,
  incomplete = EXCLUDED.incomplete,
  revision = EXCLUDED.revision,
  list_published_on = EXCLUDED.list_published_on,
  assessed_at = EXCLUDED.assessed_at,
  level_changed_at = CASE
    WHEN sanctions_risk_assessments.level IS DISTINCT FROM EXCLUDED.level THEN EXCLUDED.assessed_at
    ELSE sanctions_risk_assessments.level_changed_at
  END,
  updated_at = now()
`

func NewPostgresSanctionsRiskStore(querier postgresQuerier, execer postgresExecExecer) *PostgresSanctionsRiskStore {
	return &PostgresSanctionsRiskStore{Querier: querier, Execer: execer}
}

func (s *PostgresSanctionsRiskStore) ListSanctionsRiskScanTargets(ctx context.Context, limit int) ([]SanctionsRiskScanTarget, error) {
	if s == nil || s.Querier == nil {
		return nil, fmt.Errorf("sanctions risk store is nil")
	}
	if limit <= 0 {
		return []SanctionsRiskScanTarget{}, nil
	}

	rows, err := s.Querier.Query(ctx, listSanctionsRiskScanTargetsSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("list sanctions risk scan targets: %w", err)
	}
	defer rows.Close()

	targets := make([]SanctionsRiskScanTarget, 0)
	for rows.Next() {
		var (
			target     SanctionsRiskScanTarget
			level      *string
			reasonKeys []string
			revision   *int
		)
		if err := rows.Scan(&target.Address, &target.ItemKeys, &level, &reasonKeys, &revision); err != nil {
			return nil, fmt.Errorf("scan sanctions risk scan target: %w", err)
		}
		if level != nil {
			snapshot := domain.SanctionsRiskSnapshot{
				Level:      domain.SanctionsRiskLevel(*level),
				ReasonKeys: reasonKeys,
			}
			if revision != nil {
				snapshot.Revision = *revision
			}
			target.Previous = &snapshot
		}
		targets = append(targets, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list sanctions risk scan targets: %w", err)
	}
	return targets, nil
}

func (s *PostgresSanctionsRiskStore) SaveSanctionsRiskAssessment(ctx context.Context, record SanctionsRiskRecord) error {
	if s == nil || s.Execer == nil {
		return fmt.Errorf("sanctions risk store is nil")
	}
	address := strings.TrimSpace(record.Address)
	if record.Chain == "" || address == "" {
		return fmt.Errorf("sanctions risk record needs a chain and an address")
	}
	if record.ListPublishedOn.IsZero() || record.AssessedAt.IsZero() {
		return fmt.Errorf("sanctions risk record needs the list publication date and the assessment time")
	}
	level := record.Assessment.Level
	if level == "" {
		level = domain.SanctionsRiskNone
	}
	reasons, err := json.Marshal(record.Assessment.Summary())
	if err != nil {
		return fmt.Errorf("encode sanctions risk reasons: %w", err)
	}

	_, err = s.Execer.Exec(
		ctx,
		saveSanctionsRiskAssessmentSQL,
		string(record.Chain),
		address,
		string(level),
		record.Assessment.ReasonKeys(),
		reasons,
		record.Assessment.Incomplete,
		record.Revision,
		record.ListPublishedOn.UTC(),
		record.AssessedAt.UTC(),
	)
	if err != nil {
		return fmt.Errorf("save sanctions risk assessment: %w", err)
	}
	return nil
}
