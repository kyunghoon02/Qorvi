package db

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/qorvi/qorvi/packages/domain"
)

// ExposureGraphReader reads what an exposure trace needs to know about
// addresses: their transfers and what kind of entity they belong to.
type ExposureGraphReader interface {
	// ReadExposureTransfers returns, for each frontier address, the transfers
	// that can continue a trace in the given direction: at most limit as the
	// indexed wallet and at most limit as another wallet's counterparty, the
	// ones closest in time to the entry's bound first. The same transfer can
	// appear twice when both ends are indexed wallets.
	ReadExposureTransfers(
		ctx context.Context,
		chain domain.Chain,
		direction domain.ExposureDirection,
		frontier []domain.ExposureFrontierEntry,
		limit int,
	) ([]domain.Transfer, error)
	// ReadAddressEntityTypes returns the entity types known for each address,
	// from its assigned entity and from its labels. Addresses with none are
	// absent from the result.
	ReadAddressEntityTypes(ctx context.Context, chain domain.Chain, addresses []string) (map[string][]string, error)
}

type PostgresExposureStore struct {
	Querier postgresQuerier
}

func NewPostgresExposureStore(querier postgresQuerier) *PostgresExposureStore {
	return &PostgresExposureStore{Querier: querier}
}

// A row of transactions describes a transfer from the side of one indexed
// wallet: "inbound" means the counterparty paid the wallet, "outbound" the
// reverse. A transfer that touches an address is therefore stored either on
// the address's own rows, or on the rows of the wallet at the other end with
// the direction flipped. The query reads both and returns the address at the
// other end as counterparty.
//
// Placeholders: %[1]s direction on the address's own rows, %[2]s direction on
// the other wallet's rows, %[3]s comparison against the bound, %[4]s sort
// order that puts the transfers nearest the bound first.
const exposureTransfersSQLTemplate = `
SELECT
  frontier.address,
  found.counterparty,
  found.tx_hash,
  found.observed_at,
  found.amount,
  found.token_symbol,
  found.token_address
FROM unnest($2::text[], $3::timestamptz[]) AS frontier(address, bound)
CROSS JOIN LATERAL (
  (
    SELECT
      lower(t.counterparty_address) AS counterparty,
      t.tx_hash,
      t.observed_at,
      COALESCE(t.amount, '') AS amount,
      COALESCE(t.token_symbol, '') AS token_symbol,
      COALESCE(lower(t.token_address), '') AS token_address
    FROM wallets w
    JOIN transactions t ON t.wallet_id = w.id
    WHERE w.chain = $1
      AND lower(w.address) = frontier.address
      AND t.direction = '%[1]s'
      AND t.counterparty_chain = $1
      AND t.counterparty_address <> ''
      AND (frontier.bound IS NULL OR t.observed_at %[3]s frontier.bound)
    ORDER BY t.observed_at %[4]s, t.tx_hash
    LIMIT $4
  )
  UNION ALL
  (
    SELECT
      lower(w.address) AS counterparty,
      t.tx_hash,
      t.observed_at,
      COALESCE(t.amount, '') AS amount,
      COALESCE(t.token_symbol, '') AS token_symbol,
      COALESCE(lower(t.token_address), '') AS token_address
    FROM transactions t
    JOIN wallets w ON w.id = t.wallet_id
    WHERE t.counterparty_chain = $1
      AND lower(t.counterparty_address) = frontier.address
      AND t.direction = '%[2]s'
      AND w.chain = $1
      AND (frontier.bound IS NULL OR t.observed_at %[3]s frontier.bound)
    ORDER BY t.observed_at %[4]s, t.tx_hash
    LIMIT $4
  )
) AS found
ORDER BY frontier.address, found.observed_at %[4]s, found.tx_hash, found.counterparty`

var (
	// Inbound trace: who paid the address, at or before the bound, latest first.
	exposureInboundTransfersSQL = fmt.Sprintf(exposureTransfersSQLTemplate, "inbound", "outbound", "<=", "DESC")
	// Outbound trace: whom the address paid, at or after the bound, earliest first.
	exposureOutboundTransfersSQL = fmt.Sprintf(exposureTransfersSQLTemplate, "outbound", "inbound", ">=", "ASC")
)

const addressEntityTypesSQL = `
SELECT lower(w.address) AS address, e.entity_type
FROM wallets w
JOIN entities e ON e.entity_key = w.entity_key
WHERE w.chain = $1
  AND lower(w.address) = ANY($2::text[])
  AND e.entity_type <> ''
UNION
SELECT lower(w.address) AS address, el.entity_type
FROM wallets w
JOIN entity_label_memberships m ON m.wallet_id = w.id
JOIN entity_labels el ON el.id = m.label_id
WHERE w.chain = $1
  AND lower(w.address) = ANY($2::text[])
  AND el.entity_type <> ''
ORDER BY 1, 2`

func (s *PostgresExposureStore) ReadExposureTransfers(
	ctx context.Context,
	chain domain.Chain,
	direction domain.ExposureDirection,
	frontier []domain.ExposureFrontierEntry,
	limit int,
) ([]domain.Transfer, error) {
	if s == nil || s.Querier == nil {
		return nil, fmt.Errorf("exposure store is nil")
	}
	if len(frontier) == 0 || limit <= 0 {
		return []domain.Transfer{}, nil
	}

	query := exposureInboundTransfersSQL
	switch direction {
	case domain.ExposureDirectionInbound:
	case domain.ExposureDirectionOutbound:
		query = exposureOutboundTransfersSQL
	default:
		return nil, fmt.Errorf("unsupported exposure direction %q", direction)
	}

	addresses := make([]string, 0, len(frontier))
	bounds := make([]*time.Time, 0, len(frontier))
	for _, entry := range frontier {
		addresses = append(addresses, entry.Address)
		if entry.Bound.IsZero() {
			bounds = append(bounds, nil)
			continue
		}
		bound := entry.Bound.UTC()
		bounds = append(bounds, &bound)
	}

	rows, err := s.Querier.Query(ctx, query, normalizeExposureChain(chain), addresses, bounds, limit)
	if err != nil {
		return nil, fmt.Errorf("read exposure transfers: %w", err)
	}
	defer rows.Close()

	transfers := make([]domain.Transfer, 0)
	for rows.Next() {
		var (
			address      string
			counterparty string
			transfer     domain.Transfer
		)
		if err := rows.Scan(
			&address,
			&counterparty,
			&transfer.TxHash,
			&transfer.ObservedAt,
			&transfer.Amount,
			&transfer.TokenSymbol,
			&transfer.TokenAddress,
		); err != nil {
			return nil, fmt.Errorf("scan exposure transfer: %w", err)
		}
		transfer.From, transfer.To = counterparty, address
		if direction == domain.ExposureDirectionOutbound {
			transfer.From, transfer.To = address, counterparty
		}
		transfer.ObservedAt = transfer.ObservedAt.UTC()
		transfers = append(transfers, transfer)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate exposure transfers: %w", err)
	}
	return transfers, nil
}

func (s *PostgresExposureStore) ReadAddressEntityTypes(
	ctx context.Context,
	chain domain.Chain,
	addresses []string,
) (map[string][]string, error) {
	if s == nil || s.Querier == nil {
		return nil, fmt.Errorf("exposure store is nil")
	}
	entityTypes := make(map[string][]string)
	if len(addresses) == 0 {
		return entityTypes, nil
	}

	rows, err := s.Querier.Query(ctx, addressEntityTypesSQL, normalizeExposureChain(chain), addresses)
	if err != nil {
		return nil, fmt.Errorf("read address entity types: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var address, entityType string
		if err := rows.Scan(&address, &entityType); err != nil {
			return nil, fmt.Errorf("scan address entity type: %w", err)
		}
		entityTypes[address] = append(entityTypes[address], entityType)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate address entity types: %w", err)
	}
	return entityTypes, nil
}

func normalizeExposureChain(chain domain.Chain) string {
	return strings.ToLower(strings.TrimSpace(string(chain)))
}
