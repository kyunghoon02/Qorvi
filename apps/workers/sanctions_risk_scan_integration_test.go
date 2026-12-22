package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/qorvi/qorvi/packages/db"
	"github.com/qorvi/qorvi/packages/domain"
)

// This test runs the risk scan the way the worker binary wires it: the real
// stores and the real alert dispatcher over PostgreSQL with every migration
// applied. It is skipped unless QORVI_TEST_POSTGRES_URL is set.

const riskScanTestPostgresEnv = "QORVI_TEST_POSTGRES_URL"

type riskScanDatabase struct {
	t       *testing.T
	clients *db.StorageClients
	txCount int
}

func newRiskScanDatabase(t *testing.T) *riskScanDatabase {
	t.Helper()

	url := os.Getenv(riskScanTestPostgresEnv)
	if url == "" {
		t.Skipf("%s is not set", riskScanTestPostgresEnv)
	}
	files, err := filepath.Glob("../../infra/migrations/postgres/*.sql")
	if err != nil || len(files) == 0 {
		t.Fatalf("find migrations: %v (%d files)", err, len(files))
	}
	sort.Strings(files)

	ctx := context.Background()
	schema := fmt.Sprintf("risk_scan_test_%d", time.Now().UnixNano())
	admin, err := db.OpenPostgresPool(ctx, db.PostgresConfig{DSN: url})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})

	// Every connection of the pool works inside the test's own schema.
	separator := "?"
	if strings.Contains(url, "?") {
		separator = "&"
	}
	pool, err := db.OpenPostgresPool(ctx, db.PostgresConfig{DSN: url + separator + "search_path=" + schema})
	if err != nil {
		t.Fatalf("connect to schema: %v", err)
	}
	t.Cleanup(pool.Close)

	for _, file := range files {
		migration, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if _, err := pool.Exec(ctx, string(migration)); err != nil {
			t.Fatalf("apply %s: %v", filepath.Base(file), err)
		}
	}
	return &riskScanDatabase{t: t, clients: &db.StorageClients{Postgres: pool}}
}

// scan runs one scan at the given time with the worker's own wiring.
func (d *riskScanDatabase) scan(at time.Time) SanctionsRiskScanReport {
	d.t.Helper()

	now := func() time.Time { return at }
	service := SanctionsRiskScanService{
		Targets:   db.NewSanctionsRiskStoreFromClients(d.clients),
		Graph:     db.NewExposureStoreFromClients(d.clients),
		Sanctions: db.NewSanctionsStoreFromClients(d.clients),
		Alerts: &WalletSignalAlertDispatcher{
			Rules:  db.NewAlertStoreFromClients(d.clients),
			Events: db.NewAlertStoreFromClients(d.clients),
			Now:    now,
		},
		JobRuns: db.NewJobRunStoreFromClients(d.clients),
		Now:     now,
	}
	report, err := service.RunScan(context.Background())
	if err != nil {
		d.t.Fatalf("scan at %s: %v", at.Format(time.RFC3339), err)
	}
	return report
}

func (d *riskScanDatabase) exec(sql string, args ...any) {
	d.t.Helper()

	if _, err := d.clients.Postgres.Exec(context.Background(), sql, args...); err != nil {
		d.t.Fatalf("exec %q: %v", sql, err)
	}
}

func (d *riskScanDatabase) count(sql string, args ...any) int {
	d.t.Helper()

	var count int
	if err := d.clients.Postgres.QueryRow(context.Background(), sql, args...).Scan(&count); err != nil {
		d.t.Fatalf("query %q: %v", sql, err)
	}
	return count
}

// transfer stores one transfer as an indexed wallet's transaction row, with
// the addresses in mixed case the way providers return them.
func (d *riskScanDatabase) transfer(wallet string, direction string, counterparty string, day int) {
	d.t.Helper()

	stored := func(address string) string { return "0x" + strings.ToUpper(address[2:]) }
	var walletID string
	err := d.clients.Postgres.QueryRow(context.Background(), `
WITH existing AS (
  SELECT id FROM wallets WHERE chain = 'evm' AND address = $1
), inserted AS (
  INSERT INTO wallets (chain, address, display_name)
  SELECT 'evm', $1, 'test wallet' WHERE NOT EXISTS (SELECT 1 FROM existing)
  RETURNING id
)
SELECT id::text FROM existing UNION ALL SELECT id::text FROM inserted`, stored(wallet)).Scan(&walletID)
	if err != nil {
		d.t.Fatalf("index wallet %s: %v", wallet, err)
	}
	d.txCount++
	d.exec(`
INSERT INTO transactions (
  chain, tx_hash, wallet_id, direction, counterparty_chain, counterparty_address,
  amount, token_symbol, token_address, raw_payload_path, observed_at
) VALUES ('evm', $1, $2, $3, 'evm', $4, '1.5', 'USDT', '0xDAC17F958D2ee523a2206206994597C13D831ec7', 'test://payload', $5)`,
		fmt.Sprintf("0xtx%04d", d.txCount), walletID, direction, stored(counterparty),
		time.Date(2026, time.June, day, 12, 0, 0, 0, time.UTC),
	)
}

func (d *riskScanDatabase) syncList(publishedOn time.Time, addresses ...string) {
	d.t.Helper()

	listedOn := time.Date(2024, time.March, 5, 0, 0, 0, 0, time.UTC)
	rows := make([]domain.SanctionedAddress, 0, len(addresses))
	for index, address := range addresses {
		rows = append(rows, domain.SanctionedAddress{
			ListSource:    domain.SanctionsListOFACSDN,
			EntityUID:     fmt.Sprintf("uid-%s", address[len(address)-2:]),
			EntityName:    fmt.Sprintf("Example Party %d", index+1),
			EntityType:    "entity",
			Programs:      []string{"CYBER2"},
			ListedOn:      &listedOn,
			AssetSymbol:   "ETH",
			Address:       address,
			AddressRaw:    address,
			AddressFamily: domain.AddressFamilyEVM,
		})
	}
	if _, err := db.NewSanctionsStoreFromClients(d.clients).SyncSanctionsList(context.Background(), db.SanctionsListSyncRequest{
		ListSource:  domain.SanctionsListOFACSDN,
		PublishedOn: publishedOn,
		SyncedAt:    publishedOn.Add(6 * time.Hour),
		Addresses:   rows,
	}); err != nil {
		d.t.Fatalf("sync sanctions list: %v", err)
	}
}

func (d *riskScanDatabase) alertRule(owner string, watchlistID string, name string, cooldownSeconds int) string {
	d.t.Helper()

	rule, err := db.NewAlertStoreFromClients(d.clients).CreateAlertRule(context.Background(), db.AlertRuleCreate{
		OwnerUserID: owner,
		Name:        name,
		RuleType:    "watchlist_signal",
		Definition: map[string]any{
			"watchlistId":     watchlistID,
			"signalTypes":     []any{"sanctions_risk"},
			"minimumSeverity": "medium",
		},
		IsEnabled:       true,
		CooldownSeconds: cooldownSeconds,
	})
	if err != nil {
		d.t.Fatalf("create alert rule: %v", err)
	}
	return rule.ID
}

type riskScanStoredRow struct {
	level      string
	revision   int
	reasonKeys []string
}

func (d *riskScanDatabase) assessment(address string) riskScanStoredRow {
	d.t.Helper()

	var row riskScanStoredRow
	err := d.clients.Postgres.QueryRow(
		context.Background(),
		`SELECT level, revision, reason_keys FROM sanctions_risk_assessments WHERE chain = 'evm' AND address = $1`,
		address,
	).Scan(&row.level, &row.revision, &row.reasonKeys)
	if err != nil {
		d.t.Fatalf("read assessment of %s: %v", address, err)
	}
	return row
}

func TestSanctionsRiskScanOverPostgres(t *testing.T) {
	database := newRiskScanDatabase(t)

	exposed, clean := riskScanAddress("a1"), riskScanAddress("a2")
	firstListed, secondListed := riskScanAddress("5a"), riskScanAddress("5b")
	start := time.Date(2026, time.December, 22, 3, 0, 0, 0, time.UTC)

	database.syncList(time.Date(2026, time.December, 18, 0, 0, 0, 0, time.UTC), firstListed, secondListed)
	database.transfer(exposed, "outbound", firstListed, 5)

	// The owner pasted a checksummed-style address into the watchlist.
	spelled := "0x" + strings.ToUpper(exposed[2:])
	var watchlistID string
	if err := database.clients.Postgres.QueryRow(
		context.Background(),
		`INSERT INTO watchlists (owner_user_id, name) VALUES ('user_1', 'counterparties') RETURNING id::text`,
	).Scan(&watchlistID); err != nil {
		t.Fatalf("insert watchlist: %v", err)
	}
	for _, address := range []string{spelled, clean} {
		database.exec(`INSERT INTO watchlist_items (watchlist_id, item_type, item_key) VALUES ($1, 'wallet', $2)`, watchlistID, "evm:"+address)
	}
	hourlyRule := database.alertRule("user_1", watchlistID, "sanctions (hourly at most)", 3600)

	events := func() int { return database.count(`SELECT count(*) FROM alert_events`) }

	// 1. The first scan stores both assessments and alerts once.
	report := database.scan(start)
	if report.Assessed != 2 || report.Changed != 1 || report.AlertEvents != 1 || events() != 1 {
		t.Fatalf("first scan: %+v, %d events", report, events())
	}
	if got, want := database.assessment(exposed), (riskScanStoredRow{"high", 1, []string{"outbound:" + firstListed}}); !reflect.DeepEqual(got, want) {
		t.Fatalf("assessment = %+v, want %+v", got, want)
	}
	if got := database.assessment(clean); got.level != "none" || got.revision != 0 || len(got.reasonKeys) != 0 {
		t.Fatalf("clean assessment = %+v", got)
	}
	var signalType, severity, dedupKey, riskLevel, matchedAddress string
	if err := database.clients.Postgres.QueryRow(
		context.Background(),
		`SELECT signal_type, severity, dedup_key, payload->>'risk_level', payload->>'address' FROM alert_events`,
	).Scan(&signalType, &severity, &dedupKey, &riskLevel, &matchedAddress); err != nil {
		t.Fatalf("read alert event: %v", err)
	}
	if signalType != "sanctions_risk" || severity != "high" || riskLevel != "high" || matchedAddress != spelled ||
		dedupKey != hourlyRule+":sanctions_risk:evm:"+spelled+":revision-1" {
		t.Fatalf("event = %s %s %s %s %s", signalType, severity, dedupKey, riskLevel, matchedAddress)
	}

	// 2. Nothing changed: no second alert, inside the rule's cooldown or after it.
	report = database.scan(start.Add(10 * time.Minute))
	if report.Changed != 0 || report.AlertEvents != 0 || report.AlertsSuppressed != 1 || events() != 1 {
		t.Fatalf("scan inside the cooldown: %+v, %d events", report, events())
	}
	report = database.scan(start.Add(2 * time.Hour))
	if report.AlertEvents != 0 || report.AlertsDeduped != 1 || events() != 1 {
		t.Fatalf("scan after the cooldown: %+v, %d events", report, events())
	}

	// 3. A rule created later is told about the current state once.
	database.alertRule("user_1", watchlistID, "sanctions (every change)", 0)
	report = database.scan(start.Add(3 * time.Hour))
	if report.AlertEvents != 1 || report.AlertsDeduped != 1 || events() != 2 {
		t.Fatalf("scan after a new rule: %+v, %d events", report, events())
	}

	// 4. A second sanctioned address appears: same level, but news.
	database.transfer(exposed, "inbound", secondListed, 9)
	report = database.scan(start.Add(5 * time.Hour))
	if report.Changed != 1 || report.AlertEvents != 2 || events() != 4 {
		t.Fatalf("scan after a new sanctioned counterparty: %+v, %d events", report, events())
	}
	want := riskScanStoredRow{"high", 2, []string{"inbound:" + secondListed, "outbound:" + firstListed}}
	if got := database.assessment(exposed); !reflect.DeepEqual(got, want) {
		t.Fatalf("assessment = %+v, want %+v", got, want)
	}

	// 5. One of them is taken off the list. The record follows; nobody is alerted.
	database.syncList(time.Date(2026, time.December, 22, 0, 0, 0, 0, time.UTC), secondListed)
	report = database.scan(start.Add(8 * time.Hour))
	if report.Changed != 0 || report.AlertEvents != 0 || events() != 4 {
		t.Fatalf("scan after a delisting: %+v, %d events", report, events())
	}
	var delistedRule string
	if err := database.clients.Postgres.QueryRow(context.Background(), `
SELECT reason->>'rule'
FROM sanctions_risk_assessments, jsonb_array_elements(reasons) AS reason
WHERE address = $1 AND reason->>'sanctionedAddress' = $2`, exposed, firstListed).Scan(&delistedRule); err != nil {
		t.Fatalf("read stored reasons: %v", err)
	}
	if delistedRule != "path_to_delisted" || database.assessment(exposed).revision != 2 {
		t.Fatalf("after delisting: rule %q, assessment %+v", delistedRule, database.assessment(exposed))
	}

	// Every scan left a job run behind.
	if runs := database.count(`SELECT count(*) FROM job_runs WHERE job_name = 'sanctions-risk-scan' AND status = 'succeeded'`); runs != 6 {
		t.Fatalf("job runs = %d, want 6", runs)
	}
}

func TestSanctionsRiskScanOverPostgresWithoutAList(t *testing.T) {
	database := newRiskScanDatabase(t)
	database.exec(`INSERT INTO watchlists (id, owner_user_id, name) VALUES ('11111111-1111-1111-1111-111111111111', 'user_1', 'w')`)
	database.exec(`INSERT INTO watchlist_items (watchlist_id, item_type, item_key) VALUES ('11111111-1111-1111-1111-111111111111', 'wallet', $1)`, "evm:"+riskScanAddress("a1"))

	service := SanctionsRiskScanService{
		Targets:   db.NewSanctionsRiskStoreFromClients(database.clients),
		Graph:     db.NewExposureStoreFromClients(database.clients),
		Sanctions: db.NewSanctionsStoreFromClients(database.clients),
		JobRuns:   db.NewJobRunStoreFromClients(database.clients),
	}
	if _, err := service.RunScan(context.Background()); err == nil {
		t.Fatal("a scan without a synced list ran")
	}
	if rows := database.count(`SELECT count(*) FROM sanctions_risk_assessments`); rows != 0 {
		t.Fatalf("%d assessments were stored without a list", rows)
	}
	if runs := database.count(`SELECT count(*) FROM job_runs WHERE job_name = 'sanctions-risk-scan' AND status = 'failed'`); runs != 1 {
		t.Fatalf("failed job runs = %d, want 1", runs)
	}
}
