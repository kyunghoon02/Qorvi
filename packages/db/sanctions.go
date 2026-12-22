package db

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/qorvi/qorvi/packages/domain"
)

// ErrSanctionsListNotSynced means no publication of the list has been stored
// yet. Screening must not answer "not listed" in that state.
var ErrSanctionsListNotSynced = errors.New("sanctions list has not been synced")

// SanctionsListSyncRequest carries one fetched publication into the store.
type SanctionsListSyncRequest struct {
	ListSource  string
	PublishedOn time.Time
	Addresses   []domain.SanctionedAddress
	SyncedAt    time.Time
	// Approve is called with the planned changes before anything is written.
	// Returning an error aborts the sync and leaves the stored list untouched.
	Approve func(domain.SanctionsListSyncPlan) error
}

// SanctionsListStore replaces the stored copy of a list with a new publication.
type SanctionsListStore interface {
	SyncSanctionsList(context.Context, SanctionsListSyncRequest) (domain.SanctionsListSyncPlan, error)
}

// SanctionsScreeningReader answers lookups against the stored lists.
type SanctionsScreeningReader interface {
	// FindSanctionedAddresses returns every row, active or removed, whose
	// lookup key is one of the given normalized addresses.
	FindSanctionedAddresses(context.Context, []string) ([]domain.SanctionedAddress, error)
	// ReadSanctionsListState returns ErrSanctionsListNotSynced when the list
	// has never been stored.
	ReadSanctionsListState(context.Context, string) (domain.SanctionsListState, error)
}

type postgresTxBeginner interface {
	Begin(context.Context) (pgx.Tx, error)
}

type PostgresSanctionsStore struct {
	Querier  postgresQuerier
	Beginner postgresTxBeginner
}

const sanctionedAddressColumns = `
  list_source,
  entity_uid,
  entity_name,
  entity_type,
  programs,
  listed_on,
  asset_symbol,
  address,
  address_raw,
  address_family,
  first_seen_at,
  removed_at`

// The advisory lock serialises sync runs of one list. Without it two workers
// could both read the same stored rows, plan against them, and the slower one
// would write a plan that no longer matches what is stored.
const lockSanctionsListSQL = `SELECT pg_advisory_xact_lock(hashtextextended('sanctions_list:' || $1, 0))`

const listSanctionedAddressesSQL = `
SELECT` + sanctionedAddressColumns + `
FROM sanctioned_addresses
WHERE list_source = $1
ORDER BY entity_uid ASC, asset_symbol ASC, address ASC
`

const findSanctionedAddressesSQL = `
SELECT` + sanctionedAddressColumns + `
FROM sanctioned_addresses
WHERE address = ANY($1)
ORDER BY address ASC, removed_at ASC NULLS FIRST, entity_uid ASC, asset_symbol ASC
`

// Used for added, reinstated and updated rows alike: a reinstated row keeps
// its original first_seen_at and only loses removed_at.
const upsertSanctionedAddressSQL = `
INSERT INTO sanctioned_addresses (
  list_source,
  entity_uid,
  entity_name,
  entity_type,
  programs,
  listed_on,
  asset_symbol,
  address,
  address_raw,
  address_family,
  first_seen_at,
  removed_at,
  updated_at
) VALUES (
  $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, NULL, now()
)
ON CONFLICT (list_source, entity_uid, asset_symbol, address) DO UPDATE SET
  entity_name = EXCLUDED.entity_name,
  entity_type = EXCLUDED.entity_type,
  programs = EXCLUDED.programs,
  listed_on = EXCLUDED.listed_on,
  address_raw = EXCLUDED.address_raw,
  address_family = EXCLUDED.address_family,
  removed_at = NULL,
  updated_at = now()
`

const markSanctionedAddressRemovedSQL = `
UPDATE sanctioned_addresses
SET removed_at = $5, updated_at = now()
WHERE list_source = $1
  AND entity_uid = $2
  AND asset_symbol = $3
  AND address = $4
  AND removed_at IS NULL
`

const upsertSanctionsListStateSQL = `
INSERT INTO sanctions_list_state (
  list_source,
  published_on,
  last_synced_at,
  last_changed_at,
  active_address_count,
  updated_at
) VALUES (
  $1,
  $2,
  $3,
  $4,
  (SELECT count(*) FROM sanctioned_addresses WHERE list_source = $1 AND removed_at IS NULL),
  now()
)
ON CONFLICT (list_source) DO UPDATE SET
  published_on = EXCLUDED.published_on,
  last_synced_at = EXCLUDED.last_synced_at,
  last_changed_at = COALESCE(EXCLUDED.last_changed_at, sanctions_list_state.last_changed_at),
  active_address_count = EXCLUDED.active_address_count,
  updated_at = now()
`

const readSanctionsListStateSQL = `
SELECT list_source, published_on, last_synced_at, last_changed_at, active_address_count
FROM sanctions_list_state
WHERE list_source = $1
`

func NewPostgresSanctionsStore(querier postgresQuerier, beginner postgresTxBeginner) *PostgresSanctionsStore {
	return &PostgresSanctionsStore{Querier: querier, Beginner: beginner}
}

func NewPostgresSanctionsStoreFromPool(pool interface {
	postgresQuerier
	postgresTxBeginner
}) *PostgresSanctionsStore {
	if pool == nil {
		return nil
	}
	return NewPostgresSanctionsStore(pool, pool)
}

// SyncSanctionsList makes the stored list match a new publication.
//
// Reading the stored rows, deciding what changed and writing the changes all
// happen in one transaction, so a reader sees either the previous publication
// or the new one, never a half-applied mix, and a failure leaves the previous
// publication in place.
func (s *PostgresSanctionsStore) SyncSanctionsList(
	ctx context.Context,
	request SanctionsListSyncRequest,
) (plan domain.SanctionsListSyncPlan, err error) {
	if s == nil || s.Beginner == nil {
		return domain.SanctionsListSyncPlan{}, fmt.Errorf("sanctions store is nil")
	}
	listSource := strings.TrimSpace(request.ListSource)
	if listSource == "" {
		return domain.SanctionsListSyncPlan{}, fmt.Errorf("sanctions list source is required")
	}
	if request.PublishedOn.IsZero() {
		return domain.SanctionsListSyncPlan{}, fmt.Errorf("sanctions list publication date is required")
	}
	if request.SyncedAt.IsZero() {
		return domain.SanctionsListSyncPlan{}, fmt.Errorf("sanctions list sync time is required")
	}
	syncedAt := request.SyncedAt.UTC()

	tx, err := s.Beginner.Begin(ctx)
	if err != nil {
		return domain.SanctionsListSyncPlan{}, fmt.Errorf("begin sanctions list sync: %w", err)
	}
	defer func() {
		if err != nil {
			// The sync context may already be cancelled; rollback still has to run.
			_ = tx.Rollback(context.WithoutCancel(ctx))
		}
	}()

	if _, err = tx.Exec(ctx, lockSanctionsListSQL, listSource); err != nil {
		return domain.SanctionsListSyncPlan{}, fmt.Errorf("lock sanctions list %s: %w", listSource, err)
	}

	existing, err := querySanctionedAddresses(ctx, tx, listSanctionedAddressesSQL, listSource)
	if err != nil {
		return domain.SanctionsListSyncPlan{}, fmt.Errorf("list stored sanctioned addresses: %w", err)
	}

	plan = domain.PlanSanctionsListSync(existing, request.Addresses)
	if request.Approve != nil {
		if err = request.Approve(plan); err != nil {
			return plan, err
		}
	}

	for _, group := range [][]domain.SanctionedAddress{plan.Added, plan.Reinstated, plan.Updated} {
		for _, row := range group {
			if _, err = tx.Exec(
				ctx,
				upsertSanctionedAddressSQL,
				listSource,
				row.EntityUID,
				row.EntityName,
				row.EntityType,
				nonNilStrings(row.Programs),
				dateOrNil(row.ListedOn),
				row.AssetSymbol,
				row.Address,
				row.AddressRaw,
				string(row.AddressFamily),
				syncedAt,
			); err != nil {
				return plan, fmt.Errorf("upsert sanctioned address %s/%s: %w", row.EntityUID, row.Address, err)
			}
		}
	}
	for _, row := range plan.Removed {
		if _, err = tx.Exec(
			ctx,
			markSanctionedAddressRemovedSQL,
			listSource,
			row.EntityUID,
			row.AssetSymbol,
			row.Address,
			syncedAt,
		); err != nil {
			return plan, fmt.Errorf("mark sanctioned address removed %s/%s: %w", row.EntityUID, row.Address, err)
		}
	}

	var changedAt *time.Time
	if plan.HasChanges() {
		changedAt = &syncedAt
	}
	if _, err = tx.Exec(
		ctx,
		upsertSanctionsListStateSQL,
		listSource,
		request.PublishedOn.UTC(),
		syncedAt,
		changedAt,
	); err != nil {
		return plan, fmt.Errorf("record sanctions list state: %w", err)
	}

	if err = tx.Commit(ctx); err != nil {
		return plan, fmt.Errorf("commit sanctions list sync: %w", err)
	}
	return plan, nil
}

func (s *PostgresSanctionsStore) FindSanctionedAddresses(
	ctx context.Context,
	addresses []string,
) ([]domain.SanctionedAddress, error) {
	if s == nil || s.Querier == nil {
		return nil, fmt.Errorf("sanctions store is nil")
	}
	if len(addresses) == 0 {
		return []domain.SanctionedAddress{}, nil
	}
	rows, err := querySanctionedAddresses(ctx, s.Querier, findSanctionedAddressesSQL, addresses)
	if err != nil {
		return nil, fmt.Errorf("find sanctioned addresses: %w", err)
	}
	return rows, nil
}

func (s *PostgresSanctionsStore) ReadSanctionsListState(
	ctx context.Context,
	listSource string,
) (domain.SanctionsListState, error) {
	if s == nil || s.Querier == nil {
		return domain.SanctionsListState{}, fmt.Errorf("sanctions store is nil")
	}

	var state domain.SanctionsListState
	err := s.Querier.QueryRow(ctx, readSanctionsListStateSQL, strings.TrimSpace(listSource)).Scan(
		&state.ListSource,
		&state.PublishedOn,
		&state.LastSyncedAt,
		&state.LastChangedAt,
		&state.ActiveAddresses,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.SanctionsListState{}, ErrSanctionsListNotSynced
	}
	if err != nil {
		return domain.SanctionsListState{}, fmt.Errorf("read sanctions list state: %w", err)
	}
	state.PublishedOn = state.PublishedOn.UTC()
	state.LastSyncedAt = state.LastSyncedAt.UTC()
	if state.LastChangedAt != nil {
		changedAt := state.LastChangedAt.UTC()
		state.LastChangedAt = &changedAt
	}
	return state, nil
}

func querySanctionedAddresses(
	ctx context.Context,
	querier interface {
		Query(context.Context, string, ...any) (pgx.Rows, error)
	},
	sql string,
	args ...any,
) ([]domain.SanctionedAddress, error) {
	rows, err := querier.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]domain.SanctionedAddress, 0)
	for rows.Next() {
		var (
			item   domain.SanctionedAddress
			family string
		)
		if err := rows.Scan(
			&item.ListSource,
			&item.EntityUID,
			&item.EntityName,
			&item.EntityType,
			&item.Programs,
			&item.ListedOn,
			&item.AssetSymbol,
			&item.Address,
			&item.AddressRaw,
			&family,
			&item.FirstSeenAt,
			&item.RemovedAt,
		); err != nil {
			return nil, fmt.Errorf("scan sanctioned address: %w", err)
		}
		item.AddressFamily = domain.AddressFamily(family)
		item.FirstSeenAt = item.FirstSeenAt.UTC()
		if item.RemovedAt != nil {
			removedAt := item.RemovedAt.UTC()
			item.RemovedAt = &removedAt
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate sanctioned addresses: %w", err)
	}
	return items, nil
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func dateOrNil(value *time.Time) any {
	if value == nil {
		return nil
	}
	return value.UTC()
}
