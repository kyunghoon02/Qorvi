package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/qorvi/qorvi/packages/db"
	"github.com/qorvi/qorvi/packages/domain"
)

func riskScanAddress(label string) string {
	return "0x" + strings.Repeat("0", 40-len(label)) + label
}

var (
	riskScanListed   = riskScanAddress("5a")
	riskScanDelisted = riskScanAddress("5b")
	riskScanNow      = time.Date(2026, time.December, 22, 3, 0, 0, 0, time.UTC)
	riskScanListDate = time.Date(2026, time.December, 18, 0, 0, 0, 0, time.UTC)
)

type fakeRiskScanStore struct {
	targets   []db.SanctionsRiskScanTarget
	listErr   error
	saveErr   map[string]error
	saved     []db.SanctionsRiskRecord
	gotLimit  int
	listCalls int
}

func (f *fakeRiskScanStore) ListSanctionsRiskScanTargets(_ context.Context, limit int) ([]db.SanctionsRiskScanTarget, error) {
	f.listCalls++
	f.gotLimit = limit
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.targets, nil
}

func (f *fakeRiskScanStore) SaveSanctionsRiskAssessment(_ context.Context, record db.SanctionsRiskRecord) error {
	if err := f.saveErr[record.Address]; err != nil {
		return err
	}
	f.saved = append(f.saved, record)
	return nil
}

func (f *fakeRiskScanStore) savedFor(address string) *db.SanctionsRiskRecord {
	for index := range f.saved {
		if f.saved[index].Address == address {
			return &f.saved[index]
		}
	}
	return nil
}

// fakeRiskScanGraph serves transfers the way the stored reader does: those
// touching a frontier address on the near side of the direction, within the
// entry's time bound.
type fakeRiskScanGraph struct {
	transfers []domain.Transfer
	// failFor makes any read whose frontier holds this address fail.
	failFor string
}

func (f *fakeRiskScanGraph) ReadExposureTransfers(
	_ context.Context,
	_ domain.Chain,
	direction domain.ExposureDirection,
	frontier []domain.ExposureFrontierEntry,
	limit int,
) ([]domain.Transfer, error) {
	found := make([]domain.Transfer, 0)
	for _, entry := range frontier {
		if f.failFor != "" && entry.Address == f.failFor {
			return nil, errors.New("connection reset")
		}
		matching := make([]domain.Transfer, 0)
		for _, transfer := range f.transfers {
			near := transfer.To
			if direction == domain.ExposureDirectionOutbound {
				near = transfer.From
			}
			if near != entry.Address {
				continue
			}
			if !entry.Bound.IsZero() {
				if direction == domain.ExposureDirectionInbound && transfer.ObservedAt.After(entry.Bound) {
					continue
				}
				if direction == domain.ExposureDirectionOutbound && transfer.ObservedAt.Before(entry.Bound) {
					continue
				}
			}
			matching = append(matching, transfer)
		}
		sort.SliceStable(matching, func(i, j int) bool {
			if direction == domain.ExposureDirectionOutbound {
				return matching[i].ObservedAt.Before(matching[j].ObservedAt)
			}
			return matching[i].ObservedAt.After(matching[j].ObservedAt)
		})
		if len(matching) > limit {
			matching = matching[:limit]
		}
		found = append(found, matching...)
	}
	return found, nil
}

func (f *fakeRiskScanGraph) ReadAddressEntityTypes(context.Context, domain.Chain, []string) (map[string][]string, error) {
	return map[string][]string{}, nil
}

type fakeRiskScanSanctions struct {
	rows     []domain.SanctionedAddress
	stateErr error
}

func (f *fakeRiskScanSanctions) FindSanctionedAddresses(_ context.Context, addresses []string) ([]domain.SanctionedAddress, error) {
	wanted := make(map[string]struct{}, len(addresses))
	for _, address := range addresses {
		wanted[address] = struct{}{}
	}
	found := make([]domain.SanctionedAddress, 0)
	for _, row := range f.rows {
		if _, ok := wanted[row.Address]; ok {
			found = append(found, row)
		}
	}
	return found, nil
}

func (f *fakeRiskScanSanctions) ReadSanctionsListState(context.Context, string) (domain.SanctionsListState, error) {
	if f.stateErr != nil {
		return domain.SanctionsListState{}, f.stateErr
	}
	return domain.SanctionsListState{
		ListSource:      domain.SanctionsListOFACSDN,
		PublishedOn:     riskScanListDate,
		LastSyncedAt:    riskScanListDate.Add(6 * time.Hour),
		ActiveAddresses: 1,
	}, nil
}

func newRiskScanSanctions() *fakeRiskScanSanctions {
	listedOn := time.Date(2022, time.November, 8, 0, 0, 0, 0, time.UTC)
	removedAt := time.Date(2026, time.December, 10, 0, 0, 0, 0, time.UTC)
	row := func(uid string, address string) domain.SanctionedAddress {
		return domain.SanctionedAddress{
			ListSource:    domain.SanctionsListOFACSDN,
			EntityUID:     uid,
			EntityName:    "Example Party " + uid,
			ListedOn:      &listedOn,
			Address:       address,
			AddressFamily: domain.AddressFamilyEVM,
		}
	}
	delisted := row("200", riskScanDelisted)
	delisted.RemovedAt = &removedAt
	return &fakeRiskScanSanctions{rows: []domain.SanctionedAddress{row("100", riskScanListed), delisted}}
}

func riskScanTransfer(from string, to string, day int) domain.Transfer {
	return domain.Transfer{
		From:       from,
		To:         to,
		TxHash:     fmt.Sprintf("0x%s-%s-%d", from[len(from)-2:], to[len(to)-2:], day),
		ObservedAt: time.Date(2026, time.June, day, 0, 0, 0, 0, time.UTC),
	}
}

func riskScanTarget(address string, previous *domain.SanctionsRiskSnapshot) db.SanctionsRiskScanTarget {
	return db.SanctionsRiskScanTarget{Address: address, ItemKeys: []string{"evm:" + address}, Previous: previous}
}

type riskScanFixture struct {
	store     *fakeRiskScanStore
	graph     *fakeRiskScanGraph
	sanctions *fakeRiskScanSanctions
	alerts    *fakeAlertDispatcher
	jobRuns   *fakeSanctionsJobRunStore
	service   SanctionsRiskScanService
}

func newRiskScanFixture(targets []db.SanctionsRiskScanTarget, transfers []domain.Transfer) *riskScanFixture {
	fixture := &riskScanFixture{
		store:     &fakeRiskScanStore{targets: targets, saveErr: map[string]error{}},
		graph:     &fakeRiskScanGraph{transfers: transfers},
		sanctions: newRiskScanSanctions(),
		alerts:    &fakeAlertDispatcher{report: AlertDispatchReport{MatchedRules: 1, EventsCreated: 1}},
		jobRuns:   &fakeSanctionsJobRunStore{},
	}
	fixture.service = SanctionsRiskScanService{
		Targets:   fixture.store,
		Graph:     fixture.graph,
		Sanctions: fixture.sanctions,
		Alerts:    fixture.alerts,
		JobRuns:   fixture.jobRuns,
		Now:       func() time.Time { return riskScanNow },
	}
	return fixture
}

func TestSanctionsRiskScanAssessesStoresAndAlerts(t *testing.T) {
	t.Parallel()

	paid, clean, known, far := riskScanAddress("a1"), riskScanAddress("a2"), riskScanAddress("a3"), riskScanAddress("a4")
	hop := riskScanAddress("b1")
	fixture := newRiskScanFixture(
		[]db.SanctionsRiskScanTarget{
			riskScanTarget(paid, nil),
			riskScanTarget(clean, nil),
			// Already assessed as high for the same reason, at revision 4.
			riskScanTarget(known, &domain.SanctionsRiskSnapshot{
				Level: domain.SanctionsRiskHigh, ReasonKeys: []string{"inbound:" + riskScanListed}, Revision: 4,
			}),
			// Was low for a delisted address; a listed one now appears two hops away.
			riskScanTarget(far, &domain.SanctionsRiskSnapshot{
				Level: domain.SanctionsRiskLow, ReasonKeys: []string{"inbound:" + riskScanDelisted}, Revision: 1,
			}),
		},
		[]domain.Transfer{
			riskScanTransfer(paid, riskScanListed, 5),
			riskScanTransfer(riskScanListed, known, 6),
			riskScanTransfer(riskScanDelisted, far, 7),
			riskScanTransfer(riskScanListed, hop, 8),
			riskScanTransfer(hop, far, 9),
		},
	)

	report, err := fixture.service.RunScan(context.Background())
	if err != nil {
		t.Fatalf("run scan: %v", err)
	}

	if fixture.store.gotLimit != defaultSanctionsRiskScanLimit {
		t.Fatalf("limit = %d, want the default %d", fixture.store.gotLimit, defaultSanctionsRiskScanLimit)
	}
	wantSaved := map[string]struct {
		level    domain.SanctionsRiskLevel
		revision int
	}{
		paid:  {domain.SanctionsRiskHigh, 1},
		clean: {domain.SanctionsRiskNone, 0},
		known: {domain.SanctionsRiskHigh, 4},
		far:   {domain.SanctionsRiskMedium, 2},
	}
	if len(fixture.store.saved) != len(wantSaved) {
		t.Fatalf("saved %d records, want %d", len(fixture.store.saved), len(wantSaved))
	}
	for address, want := range wantSaved {
		record := fixture.store.savedFor(address)
		if record == nil {
			t.Fatalf("no record saved for %s", address)
		}
		if record.Assessment.Level != want.level || record.Revision != want.revision {
			t.Errorf("%s: level %q revision %d, want %q %d", address, record.Assessment.Level, record.Revision, want.level, want.revision)
		}
		if record.Chain != domain.ChainEVM || !record.ListPublishedOn.Equal(riskScanListDate) || !record.AssessedAt.Equal(riskScanNow) {
			t.Errorf("%s: record = %+v", address, record)
		}
	}

	// One signal per address above "none", whether or not it changed: the
	// dedup token decides what a rule has already been told.
	type sent struct {
		address  string
		severity domain.AlertSeverity
		token    string
	}
	got := make([]sent, 0, len(fixture.alerts.requests))
	for _, request := range fixture.alerts.requests {
		if request.SignalType != "sanctions_risk" || request.WalletRef.Chain != domain.ChainEVM || request.ObservedAt != "2026-12-22T03:00:00Z" {
			t.Fatalf("request = %+v", request)
		}
		got = append(got, sent{request.WalletRef.Address, request.Severity, request.DedupToken})
	}
	want := []sent{
		{paid, domain.AlertSeverityHigh, "revision-1"},
		{known, domain.AlertSeverityHigh, "revision-4"},
		{far, domain.AlertSeverityMedium, "revision-2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("signals = %+v, want %+v", got, want)
	}

	payload := fixture.alerts.requests[2].Payload
	if payload["risk_level"] != "medium" || payload["revision"] != 2 || payload["level_raised"] != true ||
		payload["list_published_on"] != "2026-12-18" || payload["incomplete"] != false {
		t.Fatalf("payload = %+v", payload)
	}
	if keys := payload["new_reason_keys"].([]string); !reflect.DeepEqual(keys, []string{"inbound:" + riskScanListed}) {
		t.Fatalf("new reason keys = %v", keys)
	}
	reasons := payload["reasons"].([]domain.SanctionsRiskReasonSummary)
	if len(reasons) != 2 || reasons[0].Rule != domain.SanctionsRiskRuleTwoHops || len(reasons[0].TxHashes) != 2 || reasons[1].Rule != domain.SanctionsRiskRulePathToDelisted {
		t.Fatalf("reasons = %+v", reasons)
	}

	wantReport := SanctionsRiskScanReport{
		ListPublishedOn: riskScanListDate,
		Selected:        4,
		Assessed:        4,
		ByLevel: map[domain.SanctionsRiskLevel]int{
			domain.SanctionsRiskHigh: 2, domain.SanctionsRiskMedium: 1, domain.SanctionsRiskNone: 1,
		},
		Changed:     2,
		AlertEvents: 3,
	}
	if !reflect.DeepEqual(report, wantReport) {
		t.Fatalf("report = %+v, want %+v", report, wantReport)
	}

	if len(fixture.jobRuns.entries) != 1 {
		t.Fatalf("job runs = %d, want 1", len(fixture.jobRuns.entries))
	}
	entry := fixture.jobRuns.entries[0]
	if entry.JobName != "sanctions-risk-scan" || entry.Status != db.JobRunStatusSucceeded || entry.FinishedAt == nil {
		t.Fatalf("job run = %+v", entry)
	}
	if entry.Details["assessed"] != 4 || entry.Details["changed"] != 2 || entry.Details["list_published_on"] != "2026-12-18" {
		t.Fatalf("job run details = %+v", entry.Details)
	}
	if levels := entry.Details["by_level"].(map[string]int); levels["high"] != 2 || levels["none"] != 1 {
		t.Fatalf("by_level = %v", levels)
	}
}

func TestSanctionsRiskScanSignalsEverySpellingOfAnAddress(t *testing.T) {
	t.Parallel()

	address := riskScanAddress("a1")
	checksummed := "0x" + strings.ToUpper(address[2:])
	fixture := newRiskScanFixture(
		[]db.SanctionsRiskScanTarget{{Address: address, ItemKeys: []string{"evm:" + checksummed, "evm:" + address}}},
		[]domain.Transfer{riskScanTransfer(address, riskScanListed, 5)},
	)

	if _, err := fixture.service.RunScan(context.Background()); err != nil {
		t.Fatalf("run scan: %v", err)
	}
	// Traced and stored once, under the normalized address.
	if len(fixture.store.saved) != 1 || fixture.store.saved[0].Address != address {
		t.Fatalf("saved = %+v", fixture.store.saved)
	}
	// Alert rules are matched on the watchlist's own spelling.
	spelled := []string{fixture.alerts.requests[0].WalletRef.Address, fixture.alerts.requests[1].WalletRef.Address}
	if len(fixture.alerts.requests) != 2 || !reflect.DeepEqual(spelled, []string{checksummed, address}) {
		t.Fatalf("signalled %v, want both spellings", spelled)
	}
}

func TestSanctionsRiskScanStopsWithoutAList(t *testing.T) {
	t.Parallel()

	fixture := newRiskScanFixture([]db.SanctionsRiskScanTarget{riskScanTarget(riskScanAddress("a1"), nil)}, nil)
	fixture.sanctions.stateErr = db.ErrSanctionsListNotSynced

	_, err := fixture.service.RunScan(context.Background())
	if !errors.Is(err, db.ErrSanctionsListNotSynced) {
		t.Fatalf("error = %v, want the list-not-synced error", err)
	}
	// Nothing may be stored as "none" when nothing was checked.
	if fixture.store.listCalls != 0 || len(fixture.store.saved) != 0 || len(fixture.alerts.requests) != 0 {
		t.Fatalf("the scan went on without a list: %+v", fixture.store)
	}
	if len(fixture.jobRuns.entries) != 1 || fixture.jobRuns.entries[0].Status != db.JobRunStatusFailed || fixture.jobRuns.entries[0].Details["stage"] != "list_state" {
		t.Fatalf("job runs = %+v", fixture.jobRuns.entries)
	}
}

func TestSanctionsRiskScanSkipsAnAddressThatFails(t *testing.T) {
	t.Parallel()

	broken, paid := riskScanAddress("a1"), riskScanAddress("a2")
	fixture := newRiskScanFixture(
		[]db.SanctionsRiskScanTarget{riskScanTarget(broken, nil), riskScanTarget(paid, nil)},
		[]domain.Transfer{riskScanTransfer(paid, riskScanListed, 5)},
	)
	fixture.graph.failFor = broken

	report, err := fixture.service.RunScan(context.Background())
	if err != nil {
		t.Fatalf("run scan: %v", err)
	}
	if report.Selected != 2 || report.Assessed != 1 || report.Failed != 1 {
		t.Fatalf("report = %+v", report)
	}
	// The failed address keeps its old row, so the next run takes it first.
	if fixture.store.savedFor(broken) != nil || fixture.store.savedFor(paid) == nil {
		t.Fatalf("saved = %+v", fixture.store.saved)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], broken) || !strings.Contains(report.Errors[0], "connection reset") {
		t.Fatalf("errors = %v", report.Errors)
	}
	entry := fixture.jobRuns.entries[0]
	if entry.Status != db.JobRunStatusSucceeded || entry.Details["failed"] != 1 || entry.Details["errors"] == nil {
		t.Fatalf("job run = %+v", entry)
	}
}

func TestSanctionsRiskScanFailsWhenNothingCouldBeAssessed(t *testing.T) {
	t.Parallel()

	address := riskScanAddress("a1")
	fixture := newRiskScanFixture([]db.SanctionsRiskScanTarget{riskScanTarget(address, nil)}, nil)
	fixture.graph.failFor = address

	report, err := fixture.service.RunScan(context.Background())
	if err == nil || !strings.Contains(err.Error(), "assessed none of 1 addresses") {
		t.Fatalf("error = %v", err)
	}
	if report.Failed != 1 || fixture.jobRuns.entries[0].Status != db.JobRunStatusFailed {
		t.Fatalf("report = %+v job run = %+v", report, fixture.jobRuns.entries[0])
	}
}

func TestSanctionsRiskScanWithNothingToScan(t *testing.T) {
	t.Parallel()

	fixture := newRiskScanFixture(nil, nil)

	report, err := fixture.service.RunScan(context.Background())
	if err != nil {
		t.Fatalf("run scan: %v", err)
	}
	if report.Selected != 0 || fixture.jobRuns.entries[0].Status != db.JobRunStatusSucceeded {
		t.Fatalf("report = %+v", report)
	}
}

func TestSanctionsRiskScanDoesNotAlertWhatItCouldNotStore(t *testing.T) {
	t.Parallel()

	unsaved, paid := riskScanAddress("a1"), riskScanAddress("a2")
	fixture := newRiskScanFixture(
		[]db.SanctionsRiskScanTarget{riskScanTarget(unsaved, nil), riskScanTarget(paid, nil)},
		[]domain.Transfer{riskScanTransfer(unsaved, riskScanListed, 5), riskScanTransfer(paid, riskScanListed, 6)},
	)
	fixture.store.saveErr[unsaved] = errors.New("disk full")

	report, err := fixture.service.RunScan(context.Background())
	if err != nil {
		t.Fatalf("run scan: %v", err)
	}
	// An alert for a revision that is not stored could be sent again under
	// the same revision number for a different change.
	if len(fixture.alerts.requests) != 1 || fixture.alerts.requests[0].WalletRef.Address != paid {
		t.Fatalf("signals = %+v", fixture.alerts.requests)
	}
	if report.Failed != 1 || report.Assessed != 1 {
		t.Fatalf("report = %+v", report)
	}
}

func TestSanctionsRiskScanKeepsTheAssessmentWhenAlertingFails(t *testing.T) {
	t.Parallel()

	address := riskScanAddress("a1")
	fixture := newRiskScanFixture(
		[]db.SanctionsRiskScanTarget{riskScanTarget(address, nil)},
		[]domain.Transfer{riskScanTransfer(address, riskScanListed, 5)},
	)
	fixture.alerts.report = AlertDispatchReport{}
	fixture.alerts.err = errors.New("smtp timeout")

	report, err := fixture.service.RunScan(context.Background())
	if err != nil {
		t.Fatalf("run scan: %v", err)
	}
	if fixture.store.savedFor(address) == nil || report.Assessed != 1 || report.Failed != 0 || report.AlertFailures != 1 {
		t.Fatalf("report = %+v saved = %+v", report, fixture.store.saved)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "alert: smtp timeout") {
		t.Fatalf("errors = %v", report.Errors)
	}
}

func TestSanctionsRiskScanWorksWithoutAnAlertDispatcher(t *testing.T) {
	t.Parallel()

	address := riskScanAddress("a1")
	fixture := newRiskScanFixture(
		[]db.SanctionsRiskScanTarget{riskScanTarget(address, nil)},
		[]domain.Transfer{riskScanTransfer(address, riskScanListed, 5)},
	)
	fixture.service.Alerts = nil
	fixture.service.JobRuns = nil
	fixture.service.Limit = 7

	report, err := fixture.service.RunScan(context.Background())
	if err != nil {
		t.Fatalf("run scan: %v", err)
	}
	if report.Assessed != 1 || report.AlertEvents != 0 || fixture.store.gotLimit != 7 {
		t.Fatalf("report = %+v limit = %d", report, fixture.store.gotLimit)
	}
}

func TestSanctionsRiskScanStopsWhenCancelled(t *testing.T) {
	t.Parallel()

	fixture := newRiskScanFixture([]db.SanctionsRiskScanTarget{riskScanTarget(riskScanAddress("a1"), nil)}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := fixture.service.RunScan(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if len(fixture.store.saved) != 0 {
		t.Fatalf("saved after cancellation: %+v", fixture.store.saved)
	}
	// The failed run is still recorded.
	if len(fixture.jobRuns.entries) != 1 || fixture.jobRuns.entries[0].Status != db.JobRunStatusFailed {
		t.Fatalf("job runs = %+v", fixture.jobRuns.entries)
	}
}

func TestSanctionsRiskScanRequiresDependencies(t *testing.T) {
	t.Parallel()

	complete := newRiskScanFixture(nil, nil).service
	withoutTargets, withoutGraph, withoutSanctions := complete, complete, complete
	withoutTargets.Targets = nil
	withoutGraph.Graph = nil
	withoutSanctions.Sanctions = nil

	for name, service := range map[string]SanctionsRiskScanService{
		"targets": withoutTargets, "graph": withoutGraph, "sanctions": withoutSanctions,
	} {
		if _, err := service.RunScan(context.Background()); err == nil {
			t.Fatalf("a scan without %s ran", name)
		}
	}
}

func TestRunSanctionsRiskScanMode(t *testing.T) {
	t.Parallel()

	address := riskScanAddress("a1")
	fixture := newRiskScanFixture(
		[]db.SanctionsRiskScanTarget{riskScanTarget(address, nil), riskScanTarget(riskScanAddress("a2"), nil)},
		[]domain.Transfer{riskScanTransfer(address, riskScanListed, 5)},
	)

	output, err := runSanctionsRiskScanMode(context.Background(), fixture.service)
	if err != nil {
		t.Fatalf("run mode: %v", err)
	}
	want := "Sanctions risk scan complete (list=2026-12-18, selected=2, assessed=2, failed=0, critical=0, high=1, medium=0, low=0, none=1, incomplete=0, changed=1, alert_events=1, alerts_deduped=0, alerts_suppressed=0, alert_failures=0)"
	if output != want {
		t.Fatalf("output = %q, want %q", output, want)
	}
}

func TestSanctionsRiskScanModeRequiresStorage(t *testing.T) {
	t.Parallel()

	if !requiresWorkerStorage(workerModeSanctionsRiskScan) {
		t.Fatal("the risk scan reads and writes PostgreSQL and must require storage")
	}
}

func TestSanctionsRiskScanLimitFromEnv(t *testing.T) {
	for value, want := range map[string]int{"": 200, "50": 50, " 25 ": 25, "0": 200, "-3": 200, "many": 200} {
		t.Setenv("QORVI_SANCTIONS_RISK_SCAN_LIMIT", value)
		if got := sanctionsRiskScanLimitFromEnv(); got != want {
			t.Errorf("limit for %q = %d, want %d", value, got, want)
		}
	}
}
