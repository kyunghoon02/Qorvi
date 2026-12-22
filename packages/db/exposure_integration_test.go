package db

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

	"github.com/jackc/pgx/v5"

	"github.com/qorvi/qorvi/packages/domain"
)

// These tests run the exposure queries against PostgreSQL with every
// migration applied. Like the sanctions tests they are skipped unless
// QORVI_TEST_POSTGRES_URL is set.

const postgresMigrationsGlob = "../../infra/migrations/postgres/*.sql"

// newMigratedTestDatabase creates an empty schema and applies every migration
// to it in file order, the way scripts/dev-migrate.sh does.
func newMigratedTestDatabase(t *testing.T) sanctionsTestDatabase {
	t.Helper()

	url := os.Getenv(sanctionsTestPostgresEnv)
	if url == "" {
		t.Skipf("%s is not set", sanctionsTestPostgresEnv)
	}
	files, err := filepath.Glob(postgresMigrationsGlob)
	if err != nil || len(files) == 0 {
		t.Fatalf("find migrations: %v (%d files)", err, len(files))
	}
	sort.Strings(files)

	database := sanctionsTestDatabase{
		url:    url,
		schema: fmt.Sprintf("exposure_test_%d", time.Now().UnixNano()),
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
	for _, file := range files {
		migration, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("read %s: %v", file, err)
		}
		if _, err := conn.Exec(context.Background(), string(migration)); err != nil {
			t.Fatalf("apply %s: %v", filepath.Base(file), err)
		}
	}
	return database
}

// exposureAddress returns a lowercase 20-byte address ending in the given
// label, which keeps test data readable: exposureAddress("a") ends in ...0a.
func exposureAddress(label string) string {
	return "0x" + strings.Repeat("0", 40-len(label)) + label
}

// asStored returns the address the way a provider might hand it over, with
// upper-case hex digits, to prove lookups do not depend on case.
func asStored(address string) string {
	return "0x" + strings.ToUpper(address[2:])
}

type exposureFixture struct {
	t       *testing.T
	conn    *pgx.Conn
	wallets map[string]string
	txCount int
}

func newExposureFixture(t *testing.T, database sanctionsTestDatabase) *exposureFixture {
	t.Helper()
	return &exposureFixture{t: t, conn: database.connect(t), wallets: map[string]string{}}
}

// indexWallet stores a wallet row, which makes the address an indexed wallet
// that can own transaction rows.
func (f *exposureFixture) indexWallet(chain string, address string) string {
	f.t.Helper()

	key := chain + "|" + address
	if id, ok := f.wallets[key]; ok {
		return id
	}
	var id string
	err := f.conn.QueryRow(
		context.Background(),
		`INSERT INTO wallets (chain, address, display_name) VALUES ($1, $2, $3) RETURNING id::text`,
		chain, asStored(address), "wallet "+address[len(address)-4:],
	).Scan(&id)
	if err != nil {
		f.t.Fatalf("insert wallet %s: %v", address, err)
	}
	f.wallets[key] = id
	return id
}

// record stores one transactions row on wallet's side: direction "inbound"
// means counterparty paid wallet, "outbound" means wallet paid counterparty.
func (f *exposureFixture) record(wallet string, direction string, counterparty string, dayOfYear int, txHash string) {
	f.t.Helper()

	walletID := f.indexWallet("evm", wallet)
	if txHash == "" {
		f.txCount++
		txHash = fmt.Sprintf("0xtx%04d", f.txCount)
	}
	var counterpartyChain, counterpartyAddress any
	if counterparty != "" {
		counterpartyChain, counterpartyAddress = "evm", asStored(counterparty)
	}
	_, err := f.conn.Exec(
		context.Background(),
		`INSERT INTO transactions (
		   chain, tx_hash, wallet_id, direction, counterparty_chain, counterparty_address,
		   amount, token_symbol, token_address, raw_payload_path, observed_at
		 ) VALUES ('evm', $1, $2, $3, $4, $5, '1.5', 'USDT', '0xDAC17F958D2ee523a2206206994597C13D831ec7', 'test://payload', $6)`,
		txHash, walletID, direction, counterpartyChain, counterpartyAddress, exposureDay(dayOfYear),
	)
	if err != nil {
		f.t.Fatalf("insert transaction: %v", err)
	}
}

func exposureDay(n int) time.Time {
	return time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC).AddDate(0, 0, n-1)
}

func exposureEdges(transfers []domain.Transfer) []string {
	edges := make([]string, 0, len(transfers))
	for _, transfer := range transfers {
		edges = append(edges, fmt.Sprintf("%s>%s@%d",
			strings.TrimLeft(transfer.From[2:], "0"),
			strings.TrimLeft(transfer.To[2:], "0"),
			transfer.ObservedAt.YearDay(),
		))
	}
	return edges
}

func TestPostgresExposureStoreReadsTransfersFromBothSides(t *testing.T) {
	database := newMigratedTestDatabase(t)
	fixture := newExposureFixture(t, database)
	store := NewPostgresExposureStore(database.connect(t))

	x, a, b, c := exposureAddress("f1"), exposureAddress("a"), exposureAddress("b"), exposureAddress("c")

	// On x's own rows: a paid x, x paid b.
	fixture.record(x, "inbound", a, 3, "")
	fixture.record(x, "outbound", b, 4, "")
	// On c's rows, where x is only the counterparty: c paid x, x paid c.
	fixture.record(c, "outbound", x, 5, "")
	fixture.record(c, "inbound", x, 6, "")
	// Rows that are not transfers between two addresses.
	fixture.record(x, "unknown", a, 7, "")
	fixture.record(x, "self", x, 8, "")
	fixture.record(x, "inbound", "", 9, "")
	// Another chain's wallet with the same address string must not match.
	fixture.indexWallet("solana", x)

	frontier := []domain.ExposureFrontierEntry{{Address: x}}

	inbound, err := store.ReadExposureTransfers(context.Background(), domain.ChainEVM, domain.ExposureDirectionInbound, frontier, 10)
	if err != nil {
		t.Fatalf("inbound: %v", err)
	}
	if got, want := exposureEdges(inbound), []string{"c>f1@5", "a>f1@3"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("inbound transfers = %v, want %v (latest first)", got, want)
	}

	outbound, err := store.ReadExposureTransfers(context.Background(), domain.ChainEVM, domain.ExposureDirectionOutbound, frontier, 10)
	if err != nil {
		t.Fatalf("outbound: %v", err)
	}
	if got, want := exposureEdges(outbound), []string{"f1>b@4", "f1>c@6"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("outbound transfers = %v, want %v (earliest first)", got, want)
	}

	first := inbound[0]
	if first.From != c || first.To != x {
		t.Fatalf("addresses = %s -> %s, want lower-case %s -> %s", first.From, first.To, c, x)
	}
	if first.Amount != "1.5" || first.TokenSymbol != "USDT" || first.TokenAddress != "0xdac17f958d2ee523a2206206994597c13d831ec7" {
		t.Fatalf("transfer details = %+v", first)
	}
	if !first.ObservedAt.Equal(exposureDay(5)) {
		t.Fatalf("observed at = %s, want %s", first.ObservedAt, exposureDay(5))
	}
}

func TestPostgresExposureStoreAppliesBoundsAndLimitsPerAddress(t *testing.T) {
	database := newMigratedTestDatabase(t)
	fixture := newExposureFixture(t, database)
	store := NewPostgresExposureStore(database.connect(t))

	x, y := exposureAddress("f1"), exposureAddress("f2")
	for dayOfYear := 1; dayOfYear <= 6; dayOfYear++ {
		fixture.record(x, "inbound", exposureAddress(fmt.Sprintf("a%d", dayOfYear)), dayOfYear, "")
		fixture.record(x, "outbound", exposureAddress(fmt.Sprintf("b%d", dayOfYear)), dayOfYear, "")
		fixture.record(y, "inbound", exposureAddress(fmt.Sprintf("c%d", dayOfYear)), dayOfYear, "")
	}

	// x may only use transfers up to day 4, y has no bound. Two per address.
	frontier := []domain.ExposureFrontierEntry{
		{Address: x, Bound: exposureDay(4)},
		{Address: y},
	}
	inbound, err := store.ReadExposureTransfers(context.Background(), domain.ChainEVM, domain.ExposureDirectionInbound, frontier, 2)
	if err != nil {
		t.Fatalf("inbound: %v", err)
	}
	if got, want := exposureEdges(inbound), []string{"a4>f1@4", "a3>f1@3", "c6>f2@6", "c5>f2@5"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("inbound transfers = %v, want %v", got, want)
	}

	// Forward in time the bound is a floor and the earliest transfers come first.
	outbound, err := store.ReadExposureTransfers(
		context.Background(), domain.ChainEVM, domain.ExposureDirectionOutbound,
		[]domain.ExposureFrontierEntry{{Address: x, Bound: exposureDay(4)}}, 2,
	)
	if err != nil {
		t.Fatalf("outbound: %v", err)
	}
	if got, want := exposureEdges(outbound), []string{"f1>b4@4", "f1>b5@5"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("outbound transfers = %v, want %v", got, want)
	}

	// The limit also holds for an address that is not indexed itself and is
	// only known as the counterparty on other wallets' rows.
	z := exposureAddress("f3")
	for dayOfYear := 1; dayOfYear <= 4; dayOfYear++ {
		fixture.record(exposureAddress(fmt.Sprintf("d%d", dayOfYear)), "outbound", z, dayOfYear, "")
	}
	counterpartyOnly, err := store.ReadExposureTransfers(
		context.Background(), domain.ChainEVM, domain.ExposureDirectionInbound,
		[]domain.ExposureFrontierEntry{{Address: z, Bound: exposureDay(3)}}, 2,
	)
	if err != nil {
		t.Fatalf("counterparty only: %v", err)
	}
	if got, want := exposureEdges(counterpartyOnly), []string{"d3>f3@3", "d2>f3@2"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("counterparty-only transfers = %v, want %v", got, want)
	}

	empty, err := store.ReadExposureTransfers(context.Background(), domain.ChainEVM, domain.ExposureDirectionInbound, nil, 2)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty frontier = %v, %v; want no transfers", empty, err)
	}
	if _, err := store.ReadExposureTransfers(context.Background(), domain.ChainEVM, "sideways", frontier, 2); err == nil {
		t.Fatal("unknown direction: want an error")
	}
}

func TestPostgresExposureStoreReadsEntityTypes(t *testing.T) {
	database := newMigratedTestDatabase(t)
	fixture := newExposureFixture(t, database)
	store := NewPostgresExposureStore(database.connect(t))
	ctx := context.Background()

	exchange, bridge, plain, unknown := exposureAddress("e1"), exposureAddress("e2"), exposureAddress("e3"), exposureAddress("e4")

	// An exchange through its assigned entity.
	exchangeID := fixture.indexWallet("evm", exchange)
	if _, err := fixture.conn.Exec(ctx, `INSERT INTO entities (entity_key, entity_type) VALUES ('curated:binance', 'exchange')`); err != nil {
		t.Fatalf("insert entity: %v", err)
	}
	if _, err := fixture.conn.Exec(ctx, `UPDATE wallets SET entity_key = 'curated:binance' WHERE id = $1`, exchangeID); err != nil {
		t.Fatalf("assign entity: %v", err)
	}
	// A bridge through a label.
	bridgeID := fixture.indexWallet("evm", bridge)
	var labelID string
	if err := fixture.conn.QueryRow(ctx,
		`INSERT INTO entity_labels (label_key, label_name, label_class, entity_type)
		 VALUES ('bridge:wormhole', 'Wormhole', 'verified', 'bridge') RETURNING id::text`,
	).Scan(&labelID); err != nil {
		t.Fatalf("insert label: %v", err)
	}
	if _, err := fixture.conn.Exec(ctx,
		`INSERT INTO entity_label_memberships (wallet_id, label_id) VALUES ($1, $2)`, bridgeID, labelID,
	); err != nil {
		t.Fatalf("insert label membership: %v", err)
	}
	// A wallet nobody has labelled, and an address that is not indexed at all.
	fixture.indexWallet("evm", plain)

	got, err := store.ReadAddressEntityTypes(ctx, domain.ChainEVM, []string{exchange, bridge, plain, unknown})
	if err != nil {
		t.Fatalf("read entity types: %v", err)
	}
	want := map[string][]string{exchange: {"exchange"}, bridge: {"bridge"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("entity types = %v, want %v", got, want)
	}

	none, err := store.ReadAddressEntityTypes(ctx, domain.ChainEVM, nil)
	if err != nil || len(none) != 0 {
		t.Fatalf("no addresses = %v, %v; want empty", none, err)
	}
}

// The lookups are on lower(address). This loads enough rows for the planner to
// care, and checks that it reaches both tables through the indexes from the
// migration rather than by scanning them.
func TestPostgresExposureQueriesUseTheIndexes(t *testing.T) {
	database := newMigratedTestDatabase(t)
	conn := database.connect(t)
	ctx := context.Background()

	const wallets, transfersPerWallet = 4000, 5
	if _, err := conn.Exec(ctx, `
		INSERT INTO wallets (chain, address, display_name)
		SELECT 'evm', '0x' || upper(lpad(to_hex(n), 40, '0')), 'wallet ' || n
		FROM generate_series(1, $1::int) AS n`, wallets); err != nil {
		t.Fatalf("insert wallets: %v", err)
	}
	if _, err := conn.Exec(ctx, `
		INSERT INTO transactions (
		  chain, tx_hash, wallet_id, direction, counterparty_chain, counterparty_address, raw_payload_path, observed_at
		)
		SELECT
		  'evm',
		  '0xtx' || w.n || '-' || k,
		  w.id,
		  CASE WHEN k % 2 = 0 THEN 'inbound' ELSE 'outbound' END,
		  'evm',
		  '0x' || upper(lpad(to_hex(1 + ((w.n * 31 + k * 977) % $1::int)::int), 40, '0')),
		  'test://payload',
		  timestamptz '2026-01-01' + ((w.n + k) * interval '1 minute')
		FROM (SELECT id, row_number() OVER (ORDER BY address) AS n FROM wallets) AS w
		CROSS JOIN generate_series(1, $2::int) AS k`, wallets, transfersPerWallet); err != nil {
		t.Fatalf("insert transactions: %v", err)
	}
	if _, err := conn.Exec(ctx, "ANALYZE wallets"); err != nil {
		t.Fatalf("analyze wallets: %v", err)
	}
	if _, err := conn.Exec(ctx, "ANALYZE transactions"); err != nil {
		t.Fatalf("analyze transactions: %v", err)
	}

	frontier := []string{"0x" + fmt.Sprintf("%040x", 1234), "0x" + fmt.Sprintf("%040x", 2345)}
	bound := exposureDay(2)

	for name, query := range map[string]string{
		"inbound":  exposureInboundTransfersSQL,
		"outbound": exposureOutboundTransfersSQL,
	} {
		rows, err := conn.Query(ctx, "EXPLAIN "+query, "evm", frontier, []*time.Time{nil, &bound}, 101)
		if err != nil {
			t.Fatalf("%s: explain: %v", name, err)
		}
		plan := ""
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatalf("%s: scan plan: %v", name, err)
			}
			plan += line + "\n"
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatalf("%s: read plan: %v", name, err)
		}

		for _, index := range []string{"idx_wallets_chain_lower_address", "idx_transactions_counterparty_lower_observed_at"} {
			if !strings.Contains(plan, index) {
				t.Errorf("%s: plan does not use %s:\n%s", name, index, plan)
			}
		}
		for _, scan := range []string{"Seq Scan on wallets", "Seq Scan on transactions"} {
			if strings.Contains(plan, scan) {
				t.Errorf("%s: plan has a %s:\n%s", name, scan, plan)
			}
		}
	}

	// And the rows come back: wallet 1234 has five rows of its own.
	store := NewPostgresExposureStore(conn)
	inbound, err := store.ReadExposureTransfers(ctx, domain.ChainEVM, domain.ExposureDirectionInbound,
		[]domain.ExposureFrontierEntry{{Address: frontier[0]}}, 101)
	if err != nil {
		t.Fatalf("read transfers: %v", err)
	}
	if len(inbound) == 0 {
		t.Fatal("read transfers: want at least one inbound transfer for a loaded wallet")
	}
}

// TestExposureTraceOverPostgres runs the whole read path with real SQL: the
// trace rules from the domain package, the transfer and label queries from
// this file, and the sanctions lookup from the sanctions store.
func TestExposureTraceOverPostgres(t *testing.T) {
	database := newMigratedTestDatabase(t)
	fixture := newExposureFixture(t, database)
	ctx := context.Background()

	x, a, b := exposureAddress("f1"), exposureAddress("a"), exposureAddress("b")
	sanctioned, behindExchange := exposureAddress("5a"), exposureAddress("5b")
	exchange := exposureAddress("e1")

	// The longer-route case: a paid x on day 10, before the sanctioned address
	// paid a on day 20. But a paid b on day 32 and b paid x on day 60.
	fixture.record(x, "inbound", a, 10, "")
	fixture.record(x, "inbound", b, 60, "0xshared")
	fixture.record(b, "outbound", x, 60, "0xshared") // the same transfer, seen from b
	fixture.record(b, "inbound", a, 32, "")
	fixture.record(a, "inbound", sanctioned, 20, "")
	// A second sanctioned address that only reaches x through an exchange.
	exchangeID := fixture.indexWallet("evm", exchange)
	if _, err := fixture.conn.Exec(ctx, `INSERT INTO entities (entity_key, entity_type) VALUES ('curated:exchange', 'exchange')`); err != nil {
		t.Fatalf("insert entity: %v", err)
	}
	if _, err := fixture.conn.Exec(ctx, `UPDATE wallets SET entity_key = 'curated:exchange' WHERE id = $1`, exchangeID); err != nil {
		t.Fatalf("assign entity: %v", err)
	}
	fixture.record(x, "inbound", exchange, 70, "")
	fixture.record(exchange, "inbound", behindExchange, 65, "")

	sanctions := database.store(t)
	publishedOn := time.Date(2026, time.January, 5, 0, 0, 0, 0, time.UTC)
	if _, err := sanctions.SyncSanctionsList(ctx, SanctionsListSyncRequest{
		ListSource:  domain.SanctionsListOFACSDN,
		PublishedOn: publishedOn,
		SyncedAt:    publishedOn.Add(time.Hour),
		Addresses: []domain.SanctionedAddress{
			sanctionsTestRow("100", sanctioned, "CYBER2"),
			sanctionsTestRow("200", behindExchange, "DPRK3"),
		},
	}); err != nil {
		t.Fatalf("sync sanctions list: %v", err)
	}

	graph := NewPostgresExposureStore(database.connect(t))
	trace := domain.NewExposureTrace(x, domain.ExposureDirectionInbound, domain.ExposureLimits{MaxHops: 4})
	for {
		frontier := trace.Frontier()
		if len(frontier) == 0 {
			break
		}
		transfers, err := graph.ReadExposureTransfers(ctx, domain.ChainEVM, domain.ExposureDirectionInbound, frontier, trace.Limits().MaxTransfersPerAddress+1)
		if err != nil {
			t.Fatalf("read transfers: %v", err)
		}
		counterparts := domain.TransferCounterparts(domain.ExposureDirectionInbound, transfers)
		rows, err := sanctions.FindSanctionedAddresses(ctx, counterparts)
		if err != nil {
			t.Fatalf("find sanctioned: %v", err)
		}
		listed := map[string][]domain.SanctionedAddress{}
		for _, row := range rows {
			listed[row.Address] = append(listed[row.Address], row)
		}
		entityTypes, err := graph.ReadAddressEntityTypes(ctx, domain.ChainEVM, counterparts)
		if err != nil {
			t.Fatalf("read entity types: %v", err)
		}
		trace.Advance(domain.ExposureHop{Transfers: transfers, Sanctioned: listed, EntityTypes: entityTypes})
	}

	findings := trace.Findings()
	if len(findings) != 1 {
		t.Fatalf("findings = %d, want 1: %+v", len(findings), findings)
	}
	finding := findings[0]
	if finding.Address != sanctioned || finding.Hops != 3 {
		t.Fatalf("finding = %s in %d hops, want %s in 3", finding.Address, finding.Hops, sanctioned)
	}
	if got, want := exposureEdges(finding.Path), []string{"5a>a@20", "a>b@32", "b>f1@60"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("path = %v, want %v", got, want)
	}
	if !finding.Active() || finding.Matches[0].EntityUID != "100" {
		t.Fatalf("matches = %+v", finding.Matches)
	}

	coverage := trace.Coverage()
	if got, want := coverage.StoppedAtServices, []domain.ExposureServiceStop{{Address: exchange, EntityType: "exchange"}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("stopped at = %v, want %v", got, want)
	}
	// x's five rows hold four distinct transfers; the shared one is stored twice.
	if coverage.AddressesVisited != 2 || coverage.Truncated {
		t.Fatalf("coverage = %+v", coverage)
	}
}
