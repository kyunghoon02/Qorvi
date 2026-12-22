package db

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/qorvi/qorvi/packages/domain"
)

// fakeSanctionsTx records what a sync does to its transaction. It embeds
// pgx.Tx so only the methods the store uses need a body.
type fakeSanctionsTx struct {
	pgx.Tx
	execSQL    []string
	execErrOn  string
	committed  bool
	rolledBack bool
}

func (f *fakeSanctionsTx) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.execSQL = append(f.execSQL, sql)
	if f.execErrOn != "" && strings.Contains(sql, f.execErrOn) {
		return pgconn.CommandTag{}, errors.New("exec failed")
	}
	return pgconn.CommandTag{}, nil
}

func (f *fakeSanctionsTx) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return &fakeSanctionsEmptyRows{}, nil
}

func (f *fakeSanctionsTx) Commit(context.Context) error {
	f.committed = true
	return nil
}

func (f *fakeSanctionsTx) Rollback(context.Context) error {
	f.rolledBack = true
	return nil
}

type fakeSanctionsEmptyRows struct {
	pgx.Rows
}

func (*fakeSanctionsEmptyRows) Next() bool { return false }
func (*fakeSanctionsEmptyRows) Err() error { return nil }
func (*fakeSanctionsEmptyRows) Close()     {}

type fakeSanctionsBeginner struct {
	tx *fakeSanctionsTx
}

func (f fakeSanctionsBeginner) Begin(context.Context) (pgx.Tx, error) {
	return f.tx, nil
}

func fakeSanctionsRequest() SanctionsListSyncRequest {
	syncedAt := time.Date(2026, time.December, 1, 6, 0, 0, 0, time.UTC)
	return SanctionsListSyncRequest{
		ListSource:  domain.SanctionsListOFACSDN,
		PublishedOn: syncedAt,
		SyncedAt:    syncedAt,
		Addresses: []domain.SanctionedAddress{{
			ListSource:    domain.SanctionsListOFACSDN,
			EntityUID:     "100",
			AssetSymbol:   "ETH",
			Address:       "0x00000000000000000000000000000000000000aa",
			AddressRaw:    "0x00000000000000000000000000000000000000aa",
			AddressFamily: domain.AddressFamilyEVM,
		}},
	}
}

func TestPostgresSanctionsStoreSyncCommitsOnSuccess(t *testing.T) {
	t.Parallel()

	tx := &fakeSanctionsTx{}
	store := NewPostgresSanctionsStore(nil, fakeSanctionsBeginner{tx: tx})

	plan, err := store.SyncSanctionsList(context.Background(), fakeSanctionsRequest())
	if err != nil {
		t.Fatalf("SyncSanctionsList returned error: %v", err)
	}
	if len(plan.Added) != 1 {
		t.Fatalf("expected 1 added row, got %d", len(plan.Added))
	}
	if !tx.committed || tx.rolledBack {
		t.Fatalf("committed=%v rolledBack=%v, want a commit only", tx.committed, tx.rolledBack)
	}
	// lock, one upsert, list state: in that order.
	if len(tx.execSQL) != 3 ||
		!strings.Contains(tx.execSQL[0], "pg_advisory_xact_lock") ||
		!strings.Contains(tx.execSQL[1], "INSERT INTO sanctioned_addresses") ||
		!strings.Contains(tx.execSQL[2], "INSERT INTO sanctions_list_state") {
		t.Fatalf("unexpected statements: %q", tx.execSQL)
	}
}

func TestPostgresSanctionsStoreSyncRollsBack(t *testing.T) {
	t.Parallel()

	errRejected := errors.New("rejected")
	tests := []struct {
		name      string
		execErrOn string
		approve   func(domain.SanctionsListSyncPlan) error
	}{
		{name: "approval refuses the plan", approve: func(domain.SanctionsListSyncPlan) error { return errRejected }},
		{name: "a write fails", execErrOn: "INSERT INTO sanctioned_addresses"},
		{name: "recording the list state fails", execErrOn: "INSERT INTO sanctions_list_state"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			tx := &fakeSanctionsTx{execErrOn: test.execErrOn}
			store := NewPostgresSanctionsStore(nil, fakeSanctionsBeginner{tx: tx})
			request := fakeSanctionsRequest()
			request.Approve = test.approve

			if _, err := store.SyncSanctionsList(context.Background(), request); err == nil {
				t.Fatal("expected an error")
			}
			if tx.committed || !tx.rolledBack {
				t.Fatalf("committed=%v rolledBack=%v, want a rollback only", tx.committed, tx.rolledBack)
			}
		})
	}
}

func TestPostgresSanctionsStoreSyncValidatesRequest(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*SanctionsListSyncRequest)
	}{
		{name: "missing list source", mutate: func(r *SanctionsListSyncRequest) { r.ListSource = " " }},
		{name: "missing publication date", mutate: func(r *SanctionsListSyncRequest) { r.PublishedOn = time.Time{} }},
		{name: "missing sync time", mutate: func(r *SanctionsListSyncRequest) { r.SyncedAt = time.Time{} }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			tx := &fakeSanctionsTx{}
			store := NewPostgresSanctionsStore(nil, fakeSanctionsBeginner{tx: tx})
			request := fakeSanctionsRequest()
			test.mutate(&request)

			if _, err := store.SyncSanctionsList(context.Background(), request); err == nil {
				t.Fatal("expected a validation error")
			}
			if len(tx.execSQL) != 0 {
				t.Fatalf("an invalid request must not reach the database, ran %q", tx.execSQL)
			}
		})
	}
}

func TestPostgresSanctionsStoreNilGuards(t *testing.T) {
	t.Parallel()

	var store *PostgresSanctionsStore
	if _, err := store.SyncSanctionsList(context.Background(), fakeSanctionsRequest()); err == nil {
		t.Fatal("expected an error from a nil store")
	}
	if _, err := store.FindSanctionedAddresses(context.Background(), []string{"x"}); err == nil {
		t.Fatal("expected an error from a nil store")
	}
	if _, err := store.ReadSanctionsListState(context.Background(), domain.SanctionsListOFACSDN); err == nil {
		t.Fatal("expected an error from a nil store")
	}
	if NewSanctionsStoreFromClients(nil) != nil {
		t.Fatal("expected no store without storage clients")
	}
}
