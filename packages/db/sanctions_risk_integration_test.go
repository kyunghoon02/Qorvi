package db

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/qorvi/qorvi/packages/domain"
)

// These tests run the risk scan's queries against PostgreSQL with every
// migration applied. They are skipped unless QORVI_TEST_POSTGRES_URL is set.

type sanctionsRiskFixture struct {
	t     *testing.T
	conn  *pgx.Conn
	store *PostgresSanctionsRiskStore
}

func newSanctionsRiskFixture(t *testing.T) *sanctionsRiskFixture {
	t.Helper()

	database := newMigratedTestDatabase(t)
	conn := database.connect(t)
	return &sanctionsRiskFixture{t: t, conn: conn, store: NewPostgresSanctionsRiskStore(conn, conn)}
}

func (f *sanctionsRiskFixture) watchlist(owner string, name string) string {
	f.t.Helper()

	var id string
	err := f.conn.QueryRow(
		context.Background(),
		`INSERT INTO watchlists (owner_user_id, name) VALUES ($1, $2) RETURNING id::text`,
		owner, name,
	).Scan(&id)
	if err != nil {
		f.t.Fatalf("insert watchlist: %v", err)
	}
	return id
}

func (f *sanctionsRiskFixture) item(watchlistID string, itemType string, itemKey string) {
	f.t.Helper()

	if _, err := f.conn.Exec(
		context.Background(),
		`INSERT INTO watchlist_items (watchlist_id, item_type, item_key) VALUES ($1, $2, $3)`,
		watchlistID, itemType, itemKey,
	); err != nil {
		f.t.Fatalf("insert watchlist item %s: %v", itemKey, err)
	}
}

func (f *sanctionsRiskFixture) targets(limit int) []SanctionsRiskScanTarget {
	f.t.Helper()

	targets, err := f.store.ListSanctionsRiskScanTargets(context.Background(), limit)
	if err != nil {
		f.t.Fatalf("list targets: %v", err)
	}
	return targets
}

func (f *sanctionsRiskFixture) save(address string, assessment domain.SanctionsRiskAssessment, revision int, at time.Time) {
	f.t.Helper()

	if err := f.store.SaveSanctionsRiskAssessment(context.Background(), SanctionsRiskRecord{
		Chain:           domain.ChainEVM,
		Address:         address,
		Assessment:      assessment,
		Revision:        revision,
		ListPublishedOn: time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC),
		AssessedAt:      at,
	}); err != nil {
		f.t.Fatalf("save assessment for %s: %v", address, err)
	}
}

func riskScanTime(hour int) time.Time {
	return time.Date(2026, time.March, 2, hour, 0, 0, 0, time.UTC)
}

// riskAssessmentAt builds an assessment with one direct-transfer reason about
// the given sanctioned address, active or removed.
func riskAssessmentAt(sanctioned string, removed bool) domain.SanctionsRiskAssessment {
	row := sanctionsTestRow("100", sanctioned, "CYBER2")
	if removed {
		removedAt := riskScanTime(0)
		row.RemovedAt = &removedAt
	}
	finding := domain.ExposureFinding{
		Direction: domain.ExposureDirectionOutbound,
		Address:   sanctioned,
		Hops:      1,
		Path: []domain.Transfer{{
			From: exposureAddress("f1"), To: sanctioned, TxHash: "0xpaid",
			ObservedAt: time.Date(2026, time.February, 1, 0, 0, 0, 0, time.UTC),
		}},
		Matches: []domain.SanctionedAddress{row},
	}
	return domain.AssessSanctionsRisk(exposureAddress("f1"), nil, []domain.ExposureFinding{finding}, nil)
}

func TestPostgresSanctionsRiskStoreListsWatchlistedAddressesOnce(t *testing.T) {
	fixture := newSanctionsRiskFixture(t)

	a, b := exposureAddress("a"), exposureAddress("b")
	first := fixture.watchlist("user_1", "funds")
	second := fixture.watchlist("user_2", "counterparties")

	// The same address in two watchlists, spelled two ways.
	fixture.item(first, "wallet", "evm:"+asStored(a))
	fixture.item(second, "wallet", "evm:"+a)
	fixture.item(second, "wallet", "evm:"+b)
	// None of these can be traced.
	fixture.item(first, "wallet", "evm:0x1234")
	fixture.item(first, "wallet", "evm:not-an-address")
	fixture.item(first, "wallet", "solana:7xKXtg2CW87d97TXJSDpbD5jBkheTqA83TZRuJosgAsU")
	fixture.item(first, "token", "evm:"+exposureAddress("c"))
	fixture.item(first, "entity", "curated:exchange")

	want := []SanctionsRiskScanTarget{
		{Address: a, ItemKeys: []string{"evm:" + asStored(a), "evm:" + a}},
		{Address: b, ItemKeys: []string{"evm:" + b}},
	}
	if got := fixture.targets(10); !reflect.DeepEqual(got, want) {
		t.Fatalf("targets = %+v, want %+v", got, want)
	}
	if got := fixture.targets(0); len(got) != 0 {
		t.Fatalf("a limit of zero returned %d targets", len(got))
	}
}

func TestPostgresSanctionsRiskStoreRotatesThroughAddresses(t *testing.T) {
	fixture := newSanctionsRiskFixture(t)

	a, b, c := exposureAddress("a"), exposureAddress("b"), exposureAddress("c")
	watchlist := fixture.watchlist("user_1", "funds")
	for _, address := range []string{a, b, c} {
		fixture.item(watchlist, "wallet", "evm:"+address)
	}
	addresses := func(targets []SanctionsRiskScanTarget) []string {
		out := make([]string, 0, len(targets))
		for _, target := range targets {
			out = append(out, target.Address)
		}
		return out
	}

	// Never assessed: by address.
	if got, want := addresses(fixture.targets(2)), []string{a, b}; !reflect.DeepEqual(got, want) {
		t.Fatalf("first run = %v, want %v", got, want)
	}
	fixture.save(a, riskAssessmentAt(exposureAddress("5a"), false), 1, riskScanTime(1))
	fixture.save(b, domain.AssessSanctionsRisk(b, nil, nil, nil), 0, riskScanTime(2))

	// c has not had its turn; then the one assessed longest ago.
	if got, want := addresses(fixture.targets(2)), []string{c, a}; !reflect.DeepEqual(got, want) {
		t.Fatalf("second run = %v, want %v", got, want)
	}
	fixture.save(c, domain.AssessSanctionsRisk(c, nil, nil, nil), 0, riskScanTime(3))
	fixture.save(a, riskAssessmentAt(exposureAddress("5a"), false), 1, riskScanTime(4))

	if got, want := addresses(fixture.targets(3)), []string{b, c, a}; !reflect.DeepEqual(got, want) {
		t.Fatalf("third run = %v, want %v", got, want)
	}
}

func TestPostgresSanctionsRiskStoreRemembersTheLastAssessment(t *testing.T) {
	fixture := newSanctionsRiskFixture(t)
	ctx := context.Background()

	a, sanctioned := exposureAddress("a"), exposureAddress("5a")
	fixture.item(fixture.watchlist("user_1", "funds"), "wallet", "evm:"+a)

	fixture.save(a, riskAssessmentAt(sanctioned, false), 1, riskScanTime(1))

	targets := fixture.targets(10)
	if len(targets) != 1 || targets[0].Previous == nil {
		t.Fatalf("targets = %+v, want one with a previous snapshot", targets)
	}
	wantSnapshot := domain.SanctionsRiskSnapshot{
		Level:      domain.SanctionsRiskHigh,
		ReasonKeys: []string{"outbound:" + sanctioned},
		Revision:   1,
	}
	if !reflect.DeepEqual(*targets[0].Previous, wantSnapshot) {
		t.Fatalf("previous = %+v, want %+v", *targets[0].Previous, wantSnapshot)
	}

	readRow := func() (level string, rule string, txHash string, revision int, assessedAt time.Time, levelChangedAt time.Time) {
		t.Helper()
		err := fixture.conn.QueryRow(ctx, `
SELECT level, reasons->0->>'rule', reasons->0->'txHashes'->>0, revision, assessed_at, level_changed_at
FROM sanctions_risk_assessments WHERE chain = 'evm' AND address = $1`, a,
		).Scan(&level, &rule, &txHash, &revision, &assessedAt, &levelChangedAt)
		if err != nil {
			t.Fatalf("read row: %v", err)
		}
		return
	}

	level, rule, txHash, revision, assessedAt, levelChangedAt := readRow()
	if level != "high" || rule != "direct_transfer_with_listed" || txHash != "0xpaid" || revision != 1 {
		t.Fatalf("row = %s %s %s %d", level, rule, txHash, revision)
	}
	if !assessedAt.Equal(riskScanTime(1)) || !levelChangedAt.Equal(riskScanTime(1)) {
		t.Fatalf("times = %s / %s, want both at the first scan", assessedAt, levelChangedAt)
	}

	// The same level again: assessed_at moves, level_changed_at does not.
	fixture.save(a, riskAssessmentAt(sanctioned, false), 1, riskScanTime(5))
	_, _, _, _, assessedAt, levelChangedAt = readRow()
	if !assessedAt.Equal(riskScanTime(5)) || !levelChangedAt.Equal(riskScanTime(1)) {
		t.Fatalf("times = %s / %s, want assessed at 05:00 and level unchanged since 01:00", assessedAt, levelChangedAt)
	}

	// The sanctioned address is delisted: the level drops and its time moves.
	fixture.save(a, riskAssessmentAt(sanctioned, true), 1, riskScanTime(9))
	level, rule, _, revision, _, levelChangedAt = readRow()
	if level != "low" || rule != "path_to_delisted" || revision != 1 || !levelChangedAt.Equal(riskScanTime(9)) {
		t.Fatalf("row = %s %s rev %d changed %s, want low since 09:00", level, rule, revision, levelChangedAt)
	}

	var rows int
	if err := fixture.conn.QueryRow(ctx, `SELECT count(*) FROM sanctions_risk_assessments`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows = %d (%v), want one row per address", rows, err)
	}
}

func TestPostgresSanctionsRiskStoreRejectsBadRecords(t *testing.T) {
	fixture := newSanctionsRiskFixture(t)
	ctx := context.Background()

	valid := SanctionsRiskRecord{
		Chain:           domain.ChainEVM,
		Address:         exposureAddress("a"),
		Assessment:      domain.AssessSanctionsRisk(exposureAddress("a"), nil, nil, nil),
		ListPublishedOn: riskScanTime(0),
		AssessedAt:      riskScanTime(1),
	}

	missingAddress := valid
	missingAddress.Address = " "
	missingTimes := valid
	missingTimes.AssessedAt = time.Time{}
	for name, record := range map[string]SanctionsRiskRecord{"address": missingAddress, "assessment time": missingTimes} {
		if err := fixture.store.SaveSanctionsRiskAssessment(ctx, record); err == nil {
			t.Fatalf("a record without %s was saved", name)
		}
	}

	// The table itself refuses a level outside the rule table.
	unknownLevel := valid
	unknownLevel.Assessment.Level = "severe"
	err := fixture.store.SaveSanctionsRiskAssessment(ctx, unknownLevel)
	if err == nil || !strings.Contains(err.Error(), "sanctions_risk_assessments_level_check") {
		t.Fatalf("error = %v, want the level check constraint", err)
	}

	// An assessment without a level is "none", not an empty string.
	empty := valid
	empty.Assessment = domain.SanctionsRiskAssessment{}
	if err := fixture.store.SaveSanctionsRiskAssessment(ctx, empty); err != nil {
		t.Fatalf("save empty assessment: %v", err)
	}
	var level string
	if err := fixture.conn.QueryRow(ctx, `SELECT level FROM sanctions_risk_assessments`).Scan(&level); err != nil || level != "none" {
		t.Fatalf("level = %q (%v), want none", level, err)
	}
}
