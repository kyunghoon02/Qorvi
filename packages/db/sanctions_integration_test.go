package db

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/qorvi/qorvi/packages/domain"
)

// These tests run the real SQL against PostgreSQL. They are skipped unless
// QORVI_TEST_POSTGRES_URL points at a database the test may create schemas in:
//
//	QORVI_TEST_POSTGRES_URL=postgres://postgres:postgres@localhost:5433/qorvi go test ./packages/db/ -run Sanctions
const sanctionsTestPostgresEnv = "QORVI_TEST_POSTGRES_URL"

const sanctionsMigrationPath = "../../infra/migrations/postgres/0029_sanctioned_addresses.sql"

type sanctionsTestDatabase struct {
	url    string
	schema string
}

// newSanctionsTestDatabase creates an empty schema with the migration applied
// and drops it when the test ends, so tests never see each other's rows.
func newSanctionsTestDatabase(t *testing.T) sanctionsTestDatabase {
	t.Helper()

	url := os.Getenv(sanctionsTestPostgresEnv)
	if url == "" {
		t.Skipf("%s is not set", sanctionsTestPostgresEnv)
	}
	migration, err := os.ReadFile(sanctionsMigrationPath)
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}

	database := sanctionsTestDatabase{
		url:    url,
		schema: fmt.Sprintf("sanctions_test_%d", time.Now().UnixNano()),
	}

	admin, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := admin.Exec(context.Background(), "CREATE SCHEMA "+database.schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+database.schema+" CASCADE")
		_ = admin.Close(context.Background())
	})

	conn := database.connect(t)
	if _, err := conn.Exec(context.Background(), string(migration)); err != nil {
		t.Fatalf("apply migration: %v", err)
	}
	// Applying it twice must be harmless, the way the other migrations are.
	if _, err := conn.Exec(context.Background(), string(migration)); err != nil {
		t.Fatalf("re-apply migration: %v", err)
	}
	return database
}

func (d sanctionsTestDatabase) connect(t *testing.T) *pgx.Conn {
	t.Helper()

	conn, err := pgx.Connect(context.Background(), d.url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err := conn.Exec(context.Background(), "SET search_path TO "+d.schema); err != nil {
		t.Fatalf("set search_path: %v", err)
	}
	return conn
}

func (d sanctionsTestDatabase) store(t *testing.T) *PostgresSanctionsStore {
	t.Helper()

	conn := d.connect(t)
	return NewPostgresSanctionsStore(conn, conn)
}

const (
	sanctionsTestAddressA = "0x00000000000000000000000000000000000000aa"
	sanctionsTestAddressB = "0x00000000000000000000000000000000000000bb"
	sanctionsTestAddressC = "0x00000000000000000000000000000000000000cc"
)

func sanctionsTestRow(uid string, address string, programs ...string) domain.SanctionedAddress {
	listedOn := time.Date(2024, time.March, 5, 0, 0, 0, 0, time.UTC)
	return domain.SanctionedAddress{
		ListSource:    domain.SanctionsListOFACSDN,
		EntityUID:     uid,
		EntityName:    "Example Party " + uid,
		EntityType:    "entity",
		Programs:      programs,
		ListedOn:      &listedOn,
		AssetSymbol:   "ETH",
		Address:       address,
		AddressRaw:    address,
		AddressFamily: domain.AddressFamilyEVM,
	}
}

func sanctionsTestRequest(syncedAt time.Time, rows ...domain.SanctionedAddress) SanctionsListSyncRequest {
	return SanctionsListSyncRequest{
		ListSource:  domain.SanctionsListOFACSDN,
		PublishedOn: time.Date(syncedAt.Year(), syncedAt.Month(), syncedAt.Day(), 0, 0, 0, 0, time.UTC),
		Addresses:   rows,
		SyncedAt:    syncedAt,
	}
}

func TestPostgresSanctionsStoreSyncLifecycle(t *testing.T) {
	database := newSanctionsTestDatabase(t)
	store := database.store(t)
	ctx := context.Background()

	if _, err := store.ReadSanctionsListState(ctx, domain.SanctionsListOFACSDN); !errors.Is(err, ErrSanctionsListNotSynced) {
		t.Fatalf("state before the first sync: error = %v, want ErrSanctionsListNotSynced", err)
	}

	// Day 1: the first publication adds every address.
	day1 := time.Date(2026, time.December, 1, 6, 0, 0, 0, time.UTC)
	plan, err := store.SyncSanctionsList(ctx, sanctionsTestRequest(day1,
		sanctionsTestRow("100", sanctionsTestAddressA, "CYBER2"),
		sanctionsTestRow("100", sanctionsTestAddressB, "CYBER2"),
		sanctionsTestRow("200", sanctionsTestAddressA, "DPRK3"),
	))
	if err != nil {
		t.Fatalf("day 1 sync: %v", err)
	}
	if len(plan.Added) != 3 || plan.PreviouslyActive != 0 {
		t.Fatalf("day 1 plan: added=%d previouslyActive=%d, want 3 and 0", len(plan.Added), plan.PreviouslyActive)
	}
	state, err := store.ReadSanctionsListState(ctx, domain.SanctionsListOFACSDN)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	if state.ActiveAddresses != 3 || !state.LastSyncedAt.Equal(day1) ||
		state.LastChangedAt == nil || !state.LastChangedAt.Equal(day1) ||
		state.PublishedOn.Format(time.DateOnly) != "2026-12-01" {
		t.Fatalf("unexpected state after day 1: %+v", state)
	}

	// Day 2: the same publication again. Nothing changes except the sync time.
	day2 := day1.Add(24 * time.Hour)
	plan, err = store.SyncSanctionsList(ctx, sanctionsTestRequest(day2,
		sanctionsTestRow("100", sanctionsTestAddressA, "CYBER2"),
		sanctionsTestRow("100", sanctionsTestAddressB, "CYBER2"),
		sanctionsTestRow("200", sanctionsTestAddressA, "DPRK3"),
	))
	if err != nil {
		t.Fatalf("day 2 sync: %v", err)
	}
	if plan.HasChanges() || plan.Unchanged != 3 {
		t.Fatalf("day 2 plan should be a no-op, got %+v", plan)
	}
	state, _ = store.ReadSanctionsListState(ctx, domain.SanctionsListOFACSDN)
	if !state.LastSyncedAt.Equal(day2) || state.LastChangedAt == nil || !state.LastChangedAt.Equal(day1) {
		t.Fatalf("day 2 state: lastSynced=%s lastChanged=%v, want %s and %s",
			state.LastSyncedAt, state.LastChangedAt, day2, day1)
	}

	// Day 3: one address is dropped, one gains a program, one is new.
	day3 := day2.Add(24 * time.Hour)
	plan, err = store.SyncSanctionsList(ctx, sanctionsTestRequest(day3,
		sanctionsTestRow("100", sanctionsTestAddressA, "CYBER2", "DPRK3"),
		sanctionsTestRow("200", sanctionsTestAddressA, "DPRK3"),
		sanctionsTestRow("300", sanctionsTestAddressC, "TCO"),
	))
	if err != nil {
		t.Fatalf("day 3 sync: %v", err)
	}
	if len(plan.Added) != 1 || len(plan.Updated) != 1 || len(plan.Removed) != 1 || plan.Unchanged != 1 {
		t.Fatalf("day 3 plan: added=%d updated=%d removed=%d unchanged=%d",
			len(plan.Added), len(plan.Updated), len(plan.Removed), plan.Unchanged)
	}

	found, err := store.FindSanctionedAddresses(ctx, []string{sanctionsTestAddressA, sanctionsTestAddressB})
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if len(found) != 3 {
		t.Fatalf("expected 3 rows for addresses A and B, got %d", len(found))
	}
	// Ordered by address, so the two parties of address A come first.
	if found[0].EntityUID != "100" || !reflect.DeepEqual(found[0].Programs, []string{"CYBER2", "DPRK3"}) {
		t.Fatalf("party 100 should carry the updated programs, got %+v", found[0])
	}
	if !found[0].FirstSeenAt.Equal(day1) {
		t.Fatalf("an update must keep first_seen_at: got %s, want %s", found[0].FirstSeenAt, day1)
	}
	if found[0].ListedOn == nil || found[0].ListedOn.Format(time.DateOnly) != "2024-03-05" {
		t.Fatalf("listed_on round trip failed: %v", found[0].ListedOn)
	}
	removed := found[2]
	if removed.Address != sanctionsTestAddressB || removed.RemovedAt == nil || !removed.RemovedAt.Equal(day3) {
		t.Fatalf("address B should be kept with removed_at=%s, got %+v", day3, removed)
	}
	state, _ = store.ReadSanctionsListState(ctx, domain.SanctionsListOFACSDN)
	if state.ActiveAddresses != 3 || !state.LastChangedAt.Equal(day3) {
		t.Fatalf("day 3 state: %+v", state)
	}

	// Day 4: the dropped address is published again.
	day4 := day3.Add(24 * time.Hour)
	plan, err = store.SyncSanctionsList(ctx, sanctionsTestRequest(day4,
		sanctionsTestRow("100", sanctionsTestAddressA, "CYBER2", "DPRK3"),
		sanctionsTestRow("100", sanctionsTestAddressB, "CYBER2"),
		sanctionsTestRow("200", sanctionsTestAddressA, "DPRK3"),
		sanctionsTestRow("300", sanctionsTestAddressC, "TCO"),
	))
	if err != nil {
		t.Fatalf("day 4 sync: %v", err)
	}
	if len(plan.Reinstated) != 1 || len(plan.Added) != 0 {
		t.Fatalf("day 4 plan: reinstated=%d added=%d, want 1 and 0", len(plan.Reinstated), len(plan.Added))
	}
	found, _ = store.FindSanctionedAddresses(ctx, []string{sanctionsTestAddressB})
	if len(found) != 1 || found[0].RemovedAt != nil || !found[0].FirstSeenAt.Equal(day1) {
		t.Fatalf("reinstated row should be active with its original first_seen_at, got %+v", found)
	}
}

func TestPostgresSanctionsStoreSyncRollsBackWhenNotApproved(t *testing.T) {
	database := newSanctionsTestDatabase(t)
	store := database.store(t)
	ctx := context.Background()

	day1 := time.Date(2026, time.December, 1, 6, 0, 0, 0, time.UTC)
	if _, err := store.SyncSanctionsList(ctx, sanctionsTestRequest(day1,
		sanctionsTestRow("100", sanctionsTestAddressA, "CYBER2"),
		sanctionsTestRow("100", sanctionsTestAddressB, "CYBER2"),
	)); err != nil {
		t.Fatalf("seed sync: %v", err)
	}

	errRejected := errors.New("too many removals")
	request := sanctionsTestRequest(day1.Add(24*time.Hour), sanctionsTestRow("300", sanctionsTestAddressC, "TCO"))
	request.Approve = func(plan domain.SanctionsListSyncPlan) error {
		if len(plan.Removed) != 2 || len(plan.Added) != 1 {
			t.Errorf("approve saw removed=%d added=%d, want 2 and 1", len(plan.Removed), len(plan.Added))
		}
		return errRejected
	}
	if _, err := store.SyncSanctionsList(ctx, request); !errors.Is(err, errRejected) {
		t.Fatalf("error = %v, want the approval error", err)
	}

	found, err := store.FindSanctionedAddresses(ctx, []string{sanctionsTestAddressA, sanctionsTestAddressB, sanctionsTestAddressC})
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if len(found) != 2 || found[0].RemovedAt != nil || found[1].RemovedAt != nil {
		t.Fatalf("a rejected sync must leave the stored list untouched, got %+v", found)
	}
	state, _ := store.ReadSanctionsListState(ctx, domain.SanctionsListOFACSDN)
	if !state.LastSyncedAt.Equal(day1) {
		t.Fatalf("a rejected sync must not move last_synced_at, got %s", state.LastSyncedAt)
	}
}

func TestPostgresSanctionsStoreConcurrentSyncsAreSerialised(t *testing.T) {
	database := newSanctionsTestDatabase(t)
	ctx := context.Background()
	syncedAt := time.Date(2026, time.December, 1, 6, 0, 0, 0, time.UTC)

	const workers = 4
	plans := make([]domain.SanctionsListSyncPlan, workers)
	errs := make([]error, workers)
	stores := make([]*PostgresSanctionsStore, workers)
	for index := range stores {
		stores[index] = database.store(t)
	}

	var group sync.WaitGroup
	for index := range stores {
		group.Add(1)
		go func() {
			defer group.Done()
			plans[index], errs[index] = stores[index].SyncSanctionsList(ctx, sanctionsTestRequest(syncedAt,
				sanctionsTestRow("100", sanctionsTestAddressA, "CYBER2"),
				sanctionsTestRow("100", sanctionsTestAddressB, "CYBER2"),
			))
		}()
	}
	group.Wait()

	added := 0
	for index := range stores {
		if errs[index] != nil {
			t.Fatalf("worker %d: %v", index, errs[index])
		}
		added += len(plans[index].Added)
	}
	// Exactly one worker sees an empty table; the others wait for its commit
	// and then find nothing left to do.
	if added != 2 {
		t.Fatalf("workers added %d rows in total, want 2", added)
	}
	state, err := stores[0].ReadSanctionsListState(ctx, domain.SanctionsListOFACSDN)
	if err != nil || state.ActiveAddresses != 2 {
		t.Fatalf("state = %+v, err = %v, want 2 active addresses", state, err)
	}
}

func TestPostgresSanctionsStoreFindSanctionedAddressesWithoutInput(t *testing.T) {
	database := newSanctionsTestDatabase(t)
	store := database.store(t)

	found, err := store.FindSanctionedAddresses(context.Background(), nil)
	if err != nil || len(found) != 0 {
		t.Fatalf("found = %v, err = %v, want an empty result", found, err)
	}
}
