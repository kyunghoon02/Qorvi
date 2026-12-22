package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/qorvi/qorvi/packages/db"
	"github.com/qorvi/qorvi/packages/domain"
	"github.com/qorvi/qorvi/packages/providers"
)

type fakeSanctionsListSource struct {
	publication providers.SanctionsListPublication
	err         error
	calls       int
}

func (f *fakeSanctionsListSource) FetchSanctionsList(context.Context) (providers.SanctionsListPublication, error) {
	f.calls++
	return f.publication, f.err
}

// fakeSanctionsListStore behaves like the real store without a database: it
// plans against the rows it holds, asks for approval, and only then "writes".
type fakeSanctionsListStore struct {
	stored   []domain.SanctionedAddress
	applyErr error
	requests []db.SanctionsListSyncRequest
	applied  int
}

func (f *fakeSanctionsListStore) SyncSanctionsList(
	_ context.Context,
	request db.SanctionsListSyncRequest,
) (domain.SanctionsListSyncPlan, error) {
	f.requests = append(f.requests, request)
	plan := domain.PlanSanctionsListSync(f.stored, request.Addresses)
	if request.Approve != nil {
		if err := request.Approve(plan); err != nil {
			return plan, err
		}
	}
	if f.applyErr != nil {
		return plan, f.applyErr
	}
	f.applied++
	return plan, nil
}

type fakeSanctionsJobRunStore struct {
	entries []db.JobRunEntry
}

func (f *fakeSanctionsJobRunStore) RecordJobRun(_ context.Context, entry db.JobRunEntry) error {
	f.entries = append(f.entries, entry)
	return nil
}

func (f *fakeSanctionsJobRunStore) RecordJobRuns(_ context.Context, entries []db.JobRunEntry) error {
	f.entries = append(f.entries, entries...)
	return nil
}

func sanctionsSyncTestRows(count int) []domain.SanctionedAddress {
	rows := make([]domain.SanctionedAddress, 0, count)
	for index := range count {
		address := fmt.Sprintf("0x%040x", index+1)
		rows = append(rows, domain.SanctionedAddress{
			ListSource:    domain.SanctionsListOFACSDN,
			EntityUID:     "100",
			EntityName:    "Example Party",
			EntityType:    "entity",
			Programs:      []string{"CYBER2"},
			AssetSymbol:   "ETH",
			Address:       address,
			AddressRaw:    address,
			AddressFamily: domain.AddressFamilyEVM,
		})
	}
	return rows
}

func sanctionsSyncTestPublication(rows []domain.SanctionedAddress) providers.SanctionsListPublication {
	return providers.SanctionsListPublication{
		ListSource:           domain.SanctionsListOFACSDN,
		PublishedOn:          time.Date(2026, time.December, 18, 0, 0, 0, 0, time.UTC),
		Addresses:            rows,
		PartiesScanned:       19635,
		PartiesWithAddresses: 1,
	}
}

func TestSanctionsListSyncServiceRunSync(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, time.December, 19, 6, 0, 0, 0, time.UTC)
	stored := sanctionsSyncTestRows(30)
	// The new publication drops the last two stored rows and adds one.
	published := append(append([]domain.SanctionedAddress{}, stored[:28]...), sanctionsSyncTestRows(31)[30])

	source := &fakeSanctionsListSource{publication: sanctionsSyncTestPublication(published)}
	store := &fakeSanctionsListStore{stored: stored}
	jobRuns := &fakeSanctionsJobRunStore{}
	service := SanctionsListSyncService{
		Source:  source,
		Store:   store,
		JobRuns: jobRuns,
		Now:     func() time.Time { return now },
	}

	report, err := service.RunSync(context.Background())
	if err != nil {
		t.Fatalf("RunSync returned error: %v", err)
	}
	if report.Added != 1 || report.Removed != 2 || report.Unchanged != 28 || report.AddressesPublished != 29 {
		t.Fatalf("unexpected report %+v", report)
	}
	if store.applied != 1 {
		t.Fatalf("expected the plan to be applied once, got %d", store.applied)
	}

	request := store.requests[0]
	if request.ListSource != domain.SanctionsListOFACSDN || !request.SyncedAt.Equal(now) ||
		request.PublishedOn.Format(time.DateOnly) != "2026-12-18" {
		t.Fatalf("unexpected sync request %+v", request)
	}

	if len(jobRuns.entries) != 1 {
		t.Fatalf("expected 1 job run, got %d", len(jobRuns.entries))
	}
	entry := jobRuns.entries[0]
	if entry.JobName != workerModeSanctionsListSync || entry.Status != db.JobRunStatusSucceeded {
		t.Fatalf("unexpected job run %+v", entry)
	}
	if entry.Details["removed"] != 2 || entry.Details["added"] != 1 || entry.Details["published_on"] != "2026-12-18" {
		t.Fatalf("unexpected job run details %#v", entry.Details)
	}

	summary := buildSanctionsListSyncSummary(report)
	for _, want := range []string{"list=ofac_sdn", "published=2026-12-18", "added=1", "removed=2", "unchanged=28"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("summary %q is missing %q", summary, want)
		}
	}
}

func TestSanctionsListSyncServiceStopsBeforeWriting(t *testing.T) {
	t.Parallel()

	errFetch := errors.New("connection reset")
	tests := []struct {
		name        string
		publication providers.SanctionsListPublication
		fetchErr    error
		stored      []domain.SanctionedAddress
		wantErr     error
		wantStage   string
		wantStore   int
	}{
		{
			name:      "download fails",
			fetchErr:  errFetch,
			stored:    sanctionsSyncTestRows(30),
			wantErr:   errFetch,
			wantStage: "fetch",
		},
		{
			name:        "publication has no addresses",
			publication: sanctionsSyncTestPublication(nil),
			stored:      sanctionsSyncTestRows(30),
			wantStage:   "validate",
		},
		{
			name:        "publication would remove most of the stored list",
			publication: sanctionsSyncTestPublication(sanctionsSyncTestRows(10)),
			stored:      sanctionsSyncTestRows(30),
			wantErr:     ErrSanctionsSyncTooManyRemovals,
			wantStage:   "apply",
			wantStore:   1,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			store := &fakeSanctionsListStore{stored: test.stored}
			jobRuns := &fakeSanctionsJobRunStore{}
			service := SanctionsListSyncService{
				Source:  &fakeSanctionsListSource{publication: test.publication, err: test.fetchErr},
				Store:   store,
				JobRuns: jobRuns,
			}

			_, err := service.RunSync(context.Background())
			if err == nil {
				t.Fatal("expected an error")
			}
			if test.wantErr != nil && !errors.Is(err, test.wantErr) {
				t.Fatalf("error = %v, want %v", err, test.wantErr)
			}
			if store.applied != 0 {
				t.Fatal("nothing may be written when the sync stops")
			}
			if len(store.requests) != test.wantStore {
				t.Fatalf("store was called %d times, want %d", len(store.requests), test.wantStore)
			}
			if len(jobRuns.entries) != 1 || jobRuns.entries[0].Status != db.JobRunStatusFailed ||
				jobRuns.entries[0].Details["stage"] != test.wantStage {
				t.Fatalf("expected one failed job run at stage %q, got %+v", test.wantStage, jobRuns.entries)
			}
		})
	}
}

func TestSanctionsListSyncServiceRemovalGuard(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		stored    int
		published int
		ratio     float64
		wantErr   bool
	}{
		{name: "half removed is still allowed by default", stored: 40, published: 20},
		{name: "more than half removed is refused by default", stored: 40, published: 19, wantErr: true},
		{name: "small lists are not guarded", stored: 10, published: 1},
		{name: "a stricter limit refuses earlier", stored: 40, published: 30, ratio: 0.2, wantErr: true},
		{name: "a limit of one turns the guard off", stored: 40, published: 1, ratio: 1},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			store := &fakeSanctionsListStore{stored: sanctionsSyncTestRows(test.stored)}
			service := SanctionsListSyncService{
				Source:          &fakeSanctionsListSource{publication: sanctionsSyncTestPublication(sanctionsSyncTestRows(test.published))},
				Store:           store,
				MaxRemovalRatio: test.ratio,
			}

			_, err := service.RunSync(context.Background())
			if test.wantErr != errors.Is(err, ErrSanctionsSyncTooManyRemovals) {
				t.Fatalf("error = %v, wantErr = %v", err, test.wantErr)
			}
			if wantApplied := map[bool]int{true: 0, false: 1}[test.wantErr]; store.applied != wantApplied {
				t.Fatalf("applied = %d, want %d", store.applied, wantApplied)
			}
		})
	}
}

func TestSanctionsListSyncServiceReportsStoreFailure(t *testing.T) {
	t.Parallel()

	errStore := errors.New("commit failed")
	jobRuns := &fakeSanctionsJobRunStore{}
	service := SanctionsListSyncService{
		Source:  &fakeSanctionsListSource{publication: sanctionsSyncTestPublication(sanctionsSyncTestRows(3))},
		Store:   &fakeSanctionsListStore{applyErr: errStore},
		JobRuns: jobRuns,
	}

	if _, err := service.RunSync(context.Background()); !errors.Is(err, errStore) {
		t.Fatalf("error = %v, want %v", err, errStore)
	}
	if len(jobRuns.entries) != 1 || jobRuns.entries[0].Status != db.JobRunStatusFailed {
		t.Fatalf("expected one failed job run, got %+v", jobRuns.entries)
	}
}

func TestSanctionsListSyncServiceRequiresDependencies(t *testing.T) {
	t.Parallel()

	if _, err := (SanctionsListSyncService{Store: &fakeSanctionsListStore{}}).RunSync(context.Background()); err == nil {
		t.Fatal("expected an error without a source")
	}
	if _, err := (SanctionsListSyncService{Source: &fakeSanctionsListSource{}}).RunSync(context.Background()); err == nil {
		t.Fatal("expected an error without a store")
	}
}

func TestRunSanctionsListSyncMode(t *testing.T) {
	t.Parallel()

	service := SanctionsListSyncService{
		Source: &fakeSanctionsListSource{publication: sanctionsSyncTestPublication(sanctionsSyncTestRows(2))},
		Store:  &fakeSanctionsListStore{},
	}
	output, err := runSanctionsListSyncMode(context.Background(), service)
	if err != nil {
		t.Fatalf("runSanctionsListSyncMode returned error: %v", err)
	}
	if !strings.HasPrefix(output, "Sanctions list sync complete") || !strings.Contains(output, "added=2") {
		t.Fatalf("unexpected output %q", output)
	}
}

func TestSanctionsListSyncModeRequiresStorage(t *testing.T) {
	t.Parallel()

	if !requiresWorkerStorage(workerModeSanctionsListSync) {
		t.Fatal("the sanctions list sync mode writes to Postgres and must open storage")
	}
	if requiresProviderRegistry(workerModeSanctionsListSync) {
		t.Fatal("the sanctions list sync mode needs no chain data provider keys")
	}
}

func TestSanctionsSyncMaxRemovalRatioFromEnv(t *testing.T) {
	tests := []struct {
		raw  string
		want float64
	}{
		{raw: "", want: defaultSanctionsSyncMaxRemovalRatio},
		{raw: "0.2", want: 0.2},
		{raw: "1", want: 1},
		{raw: "-1", want: defaultSanctionsSyncMaxRemovalRatio},
		{raw: "half", want: defaultSanctionsSyncMaxRemovalRatio},
	}

	for _, test := range tests {
		t.Run("value "+test.raw, func(t *testing.T) {
			t.Setenv("QORVI_SANCTIONS_SYNC_MAX_REMOVAL_RATIO", test.raw)
			if got := sanctionsSyncMaxRemovalRatioFromEnv(); got != test.want {
				t.Fatalf("ratio = %v, want %v", got, test.want)
			}
		})
	}
}
