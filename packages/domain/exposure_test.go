package domain

import (
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"testing"
	"time"
)

func day(n int) time.Time {
	return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, n-1)
}

func transfer(from string, to string, dayOfYear int) Transfer {
	return Transfer{
		From:        from,
		To:          to,
		TxHash:      fmt.Sprintf("0x%s-%s-%d", from, to, dayOfYear),
		ObservedAt:  day(dayOfYear),
		Amount:      "1",
		TokenSymbol: "ETH",
	}
}

func listed(addresses ...string) map[string][]SanctionedAddress {
	rows := make(map[string][]SanctionedAddress, len(addresses))
	for _, address := range addresses {
		rows[address] = []SanctionedAddress{{
			ListSource: SanctionsListOFACSDN,
			EntityUID:  "uid-" + address,
			EntityName: "Entity " + address,
			Address:    address,
		}}
	}
	return rows
}

// runExposureTrace plays the caller's part: it hands the trace every transfer
// that touches the frontier, without filtering by time, so the rules under
// test are the trace's own.
func runExposureTrace(
	start string,
	direction ExposureDirection,
	limits ExposureLimits,
	transfers []Transfer,
	sanctioned map[string][]SanctionedAddress,
	entityTypes map[string][]string,
) *ExposureTrace {
	trace := NewExposureTrace(start, direction, limits)
	for rounds := 0; rounds < 100; rounds++ {
		frontier := trace.Frontier()
		if len(frontier) == 0 {
			break
		}
		inFrontier := make(map[string]struct{}, len(frontier))
		for _, entry := range frontier {
			inFrontier[entry.Address] = struct{}{}
		}
		var touching []Transfer
		for _, candidate := range transfers {
			near, _ := transferEnds(direction, candidate)
			if _, ok := inFrontier[near]; ok {
				touching = append(touching, candidate)
			}
		}
		trace.Advance(ExposureHop{Transfers: touching, Sanctioned: sanctioned, EntityTypes: entityTypes})
	}
	return trace
}

func pathString(path []Transfer) string {
	out := ""
	for index, step := range path {
		if index == 0 {
			out = step.From
		}
		out += ">" + step.To
	}
	return out
}

func TestExposureTraceInbound(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		limits    ExposureLimits
		transfers []Transfer
		wantPaths []string
	}{
		{
			name:      "sanctioned address paid the address directly",
			transfers: []Transfer{transfer("s", "x", 5)},
			wantPaths: []string{"s>x"},
		},
		{
			name:      "two hops in the order the value moved",
			transfers: []Transfer{transfer("s", "a", 3), transfer("a", "x", 5)},
			wantPaths: []string{"s>a>x"},
		},
		{
			name:      "same instant counts as possible",
			transfers: []Transfer{transfer("s", "a", 5), transfer("a", "x", 5)},
			wantPaths: []string{"s>a>x"},
		},
		{
			name: "value that arrived after the onward payment is not on the path",
			// a paid x on day 5 and only received from s on day 9.
			transfers: []Transfer{transfer("s", "a", 9), transfer("a", "x", 5)},
			wantPaths: []string{},
		},
		{
			name: "a later onward payment makes the path possible",
			// a paid x twice; the day-12 payment can carry what s sent on day 9.
			transfers: []Transfer{transfer("a", "x", 5), transfer("s", "a", 9), transfer("a", "x", 12)},
			wantPaths: []string{"s>a>x"},
		},
		{
			name: "a longer route can make an earlier address reachable in time",
			// Directly, a paid x on day 10, before s paid a on day 20. But a
			// also paid b on day 32, and b paid x on day 60.
			transfers: []Transfer{
				transfer("a", "x", 10),
				transfer("s", "a", 20),
				transfer("a", "b", 32),
				transfer("b", "x", 60),
			},
			wantPaths: []string{"s>a>b>x"},
		},
		{
			name: "an address improved during a round is read as it stood when the round began",
			// Round two expands a1 before z. Expanding a1 finds z again with
			// a later bound, but z's own expansion in the same round must
			// still use the two-transfer path it was reached by.
			transfers: []Transfer{
				transfer("a1", "x", 60),
				transfer("z", "x", 10),
				transfer("z", "a1", 32),
				transfer("s", "z", 5),
			},
			wantPaths: []string{"s>z>x"},
		},
		{
			name:      "hop limit",
			limits:    ExposureLimits{MaxHops: 2},
			transfers: []Transfer{transfer("s", "b", 1), transfer("b", "a", 2), transfer("a", "x", 3)},
			wantPaths: []string{},
		},
		{
			name:      "three hops within the default limit",
			transfers: []Transfer{transfer("s", "b", 1), transfer("b", "a", 2), transfer("a", "x", 3)},
			wantPaths: []string{"s>b>a>x"},
		},
		{
			name: "outgoing transfers are not followed",
			// x paid s; that is not where x's funds came from.
			transfers: []Transfer{transfer("x", "s", 5)},
			wantPaths: []string{},
		},
		{
			name: "cycles end",
			transfers: []Transfer{
				transfer("a", "x", 9), transfer("x", "a", 8), transfer("b", "a", 7), transfer("a", "b", 6),
			},
			wantPaths: []string{},
		},
		{
			name:      "nearest path is reported once per sanctioned address",
			transfers: []Transfer{transfer("s", "x", 9), transfer("s", "a", 3), transfer("a", "x", 5)},
			wantPaths: []string{"s>x"},
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			trace := runExposureTrace("x", ExposureDirectionInbound, test.limits, test.transfers, listed("s"), nil)
			got := []string{}
			for _, finding := range trace.Findings() {
				if finding.Hops != len(finding.Path) {
					t.Errorf("finding %s: hops %d but path has %d transfers", finding.Address, finding.Hops, len(finding.Path))
				}
				got = append(got, pathString(finding.Path))
			}
			if !reflect.DeepEqual(got, test.wantPaths) {
				t.Fatalf("paths = %v, want %v", got, test.wantPaths)
			}
		})
	}
}

func TestExposureTraceOutbound(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		transfers []Transfer
		wantPaths []string
	}{
		{
			name:      "the address paid a sanctioned address",
			transfers: []Transfer{transfer("x", "s", 5)},
			wantPaths: []string{"x>s"},
		},
		{
			name:      "two hops forward in time",
			transfers: []Transfer{transfer("x", "a", 5), transfer("a", "s", 8)},
			wantPaths: []string{"x>a>s"},
		},
		{
			name: "a payment made before the value arrived is not on the path",
			// a paid s on day 2, before x paid a on day 5.
			transfers: []Transfer{transfer("x", "a", 5), transfer("a", "s", 2)},
			wantPaths: []string{},
		},
		{
			name: "an earlier payment from the address makes the path possible",
			transfers: []Transfer{
				transfer("x", "a", 5), transfer("x", "a", 1), transfer("a", "s", 2),
			},
			wantPaths: []string{"x>a>s"},
		},
		{
			name: "a longer route can make a later address reachable in time",
			transfers: []Transfer{
				transfer("x", "a", 50),
				transfer("a", "s", 40),
				transfer("x", "b", 10),
				transfer("b", "a", 20),
			},
			wantPaths: []string{"x>b>a>s"},
		},
		{
			name:      "incoming transfers are not followed",
			transfers: []Transfer{transfer("s", "x", 5)},
			wantPaths: []string{},
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			trace := runExposureTrace("x", ExposureDirectionOutbound, ExposureLimits{}, test.transfers, listed("s"), nil)
			got := []string{}
			for _, finding := range trace.Findings() {
				got = append(got, pathString(finding.Path))
			}
			if !reflect.DeepEqual(got, test.wantPaths) {
				t.Fatalf("paths = %v, want %v", got, test.wantPaths)
			}
		})
	}
}

func TestExposureTraceStopsAtPooledServices(t *testing.T) {
	t.Parallel()

	transfers := []Transfer{transfer("s", "exchange", 1), transfer("exchange", "x", 5)}
	entityTypes := map[string][]string{"exchange": {"entity", "Exchange"}}

	trace := runExposureTrace("x", ExposureDirectionInbound, ExposureLimits{}, transfers, listed("s"), entityTypes)

	if findings := trace.Findings(); len(findings) != 0 {
		t.Fatalf("findings through an exchange = %v, want none", findings)
	}
	coverage := trace.Coverage()
	want := []ExposureServiceStop{{Address: "exchange", EntityType: "exchange"}}
	if !reflect.DeepEqual(coverage.StoppedAtServices, want) {
		t.Fatalf("stopped at = %v, want %v", coverage.StoppedAtServices, want)
	}
	if coverage.AddressesVisited != 0 {
		t.Fatalf("addresses visited = %d, want 0", coverage.AddressesVisited)
	}

	// Without the label the same transfers form a path, so the label is what
	// stopped the trace.
	unlabelled := runExposureTrace("x", ExposureDirectionInbound, ExposureLimits{}, transfers, listed("s"), nil)
	if len(unlabelled.Findings()) != 1 {
		t.Fatalf("findings without the label = %d, want 1", len(unlabelled.Findings()))
	}
}

func TestExposureTraceReportsASanctionedServiceAddress(t *testing.T) {
	t.Parallel()

	// A sanctioned address is reported even when it is also labelled as a
	// service: the list wins over the stop rule.
	transfers := []Transfer{transfer("s", "x", 5)}
	trace := runExposureTrace("x", ExposureDirectionInbound, ExposureLimits{}, transfers, listed("s"), map[string][]string{"s": {"exchange"}})

	if len(trace.Findings()) != 1 {
		t.Fatalf("findings = %d, want 1", len(trace.Findings()))
	}
}

func TestExposureTraceSkipsHighActivityAddresses(t *testing.T) {
	t.Parallel()

	limits := ExposureLimits{MaxTransfersPerAddress: 3}
	transfers := []Transfer{transfer("hub", "x", 50), transfer("s", "hub", 1)}
	for index := 0; index < 3; index++ {
		transfers = append(transfers, transfer(fmt.Sprintf("user%d", index), "hub", 2+index))
	}

	trace := runExposureTrace("x", ExposureDirectionInbound, limits, transfers, listed("s"), nil)

	if findings := trace.Findings(); len(findings) != 0 {
		t.Fatalf("findings through a high-activity address = %v, want none", findings)
	}
	coverage := trace.Coverage()
	if !reflect.DeepEqual(coverage.SkippedHighActivity, []string{"hub"}) {
		t.Fatalf("skipped = %v, want [hub]", coverage.SkippedHighActivity)
	}
	if coverage.Truncated {
		t.Fatalf("truncated = true, want false: skipping a high-activity address is a rule, not a cut")
	}

	// At the limit exactly, the address is followed.
	atLimit := runExposureTrace("x", ExposureDirectionInbound, ExposureLimits{MaxTransfersPerAddress: 4}, transfers, listed("s"), nil)
	if len(atLimit.Findings()) != 1 {
		t.Fatalf("findings at the limit = %d, want 1", len(atLimit.Findings()))
	}
}

func TestExposureTraceCutsTheStartAddressAtTheTransferLimit(t *testing.T) {
	t.Parallel()

	limits := ExposureLimits{MaxTransfersPerAddress: 2}
	// The two most recent senders are followed; the oldest one is not.
	transfers := []Transfer{
		transfer("old", "x", 1),
		transfer("mid", "x", 5),
		transfer("new", "x", 9),
		transfer("s", "old", 1),
	}

	trace := runExposureTrace("x", ExposureDirectionInbound, limits, transfers, listed("s"), nil)

	coverage := trace.Coverage()
	if !coverage.Truncated || !reflect.DeepEqual(coverage.TruncationReasons, []string{ExposureTruncatedStartTransferLimit}) {
		t.Fatalf("truncation = %v %v, want start transfer limit", coverage.Truncated, coverage.TruncationReasons)
	}
	if len(trace.Findings()) != 0 {
		t.Fatalf("findings = %d, want 0: the path runs through the transfer that was cut", len(trace.Findings()))
	}
	if coverage.AddressesVisited != 2 {
		t.Fatalf("addresses visited = %d, want 2", coverage.AddressesVisited)
	}
}

func TestExposureTraceAddressBudget(t *testing.T) {
	t.Parallel()

	transfers := []Transfer{transfer("a", "x", 3), transfer("b", "x", 2), transfer("c", "x", 1)}
	trace := runExposureTrace("x", ExposureDirectionInbound, ExposureLimits{MaxAddresses: 2}, transfers, nil, nil)

	coverage := trace.Coverage()
	if coverage.AddressesVisited != 2 {
		t.Fatalf("addresses visited = %d, want 2", coverage.AddressesVisited)
	}
	if !reflect.DeepEqual(coverage.TruncationReasons, []string{ExposureTruncatedAddressBudget}) {
		t.Fatalf("truncation reasons = %v, want address budget", coverage.TruncationReasons)
	}
}

func TestExposureTraceCountsADuplicatedTransferOnce(t *testing.T) {
	t.Parallel()

	// The same transfer is stored twice when both ends are indexed wallets.
	once := transfer("a", "x", 5)
	trace := runExposureTrace("x", ExposureDirectionInbound, ExposureLimits{}, []Transfer{once, once}, nil, nil)

	if coverage := trace.Coverage(); coverage.TransfersExamined != 1 {
		t.Fatalf("transfers examined = %d, want 1", coverage.TransfersExamined)
	}
}

func TestExposureTraceCoverageWithoutFindings(t *testing.T) {
	t.Parallel()

	transfers := []Transfer{transfer("b", "a", 1), transfer("a", "x", 2)}
	trace := runExposureTrace("x", ExposureDirectionInbound, ExposureLimits{}, transfers, nil, nil)

	coverage := trace.Coverage()
	want := ExposureCoverage{
		Direction:           ExposureDirectionInbound,
		HopsSearched:        3,
		AddressesVisited:    2,
		TransfersExamined:   2,
		StoppedAtServices:   []ExposureServiceStop{},
		SkippedHighActivity: []string{},
		TruncationReasons:   []string{},
	}
	if !reflect.DeepEqual(coverage, want) {
		t.Fatalf("coverage = %+v, want %+v", coverage, want)
	}
}

func TestExposureLimitsAreCapped(t *testing.T) {
	t.Parallel()

	trace := NewExposureTrace("x", ExposureDirectionInbound, ExposureLimits{MaxHops: 50})
	if got := trace.Limits(); got.MaxHops != MaxExposureHops {
		t.Fatalf("max hops = %d, want %d", got.MaxHops, MaxExposureHops)
	}
	if got := NewExposureTrace("x", "sideways", ExposureLimits{}).Coverage().Direction; got != ExposureDirectionInbound {
		t.Fatalf("unknown direction = %q, want inbound", got)
	}
}

func TestExposureFindingActiveAndAfterListing(t *testing.T) {
	t.Parallel()

	listedOn := day(10)
	removedAt := day(40)
	truth, falsehood := true, false

	tests := []struct {
		name       string
		finding    ExposureFinding
		wantActive bool
		wantAfter  *bool
	}{
		{
			name: "inbound transfer after the listing",
			finding: ExposureFinding{
				Direction: ExposureDirectionInbound,
				Path:      []Transfer{transfer("s", "a", 12), transfer("a", "x", 20)},
				Matches:   []SanctionedAddress{{ListedOn: &listedOn}},
			},
			wantActive: true,
			wantAfter:  &truth,
		},
		{
			name: "inbound transfer before the listing",
			finding: ExposureFinding{
				Direction: ExposureDirectionInbound,
				Path:      []Transfer{transfer("s", "a", 3), transfer("a", "x", 20)},
				Matches:   []SanctionedAddress{{ListedOn: &listedOn}},
			},
			wantActive: true,
			wantAfter:  &falsehood,
		},
		{
			name: "outbound looks at the last transfer",
			finding: ExposureFinding{
				Direction: ExposureDirectionOutbound,
				Path:      []Transfer{transfer("x", "a", 3), transfer("a", "s", 10)},
				Matches:   []SanctionedAddress{{ListedOn: &listedOn}},
			},
			wantActive: true,
			wantAfter:  &truth,
		},
		{
			name: "removed from the list",
			finding: ExposureFinding{
				Direction: ExposureDirectionInbound,
				Path:      []Transfer{transfer("s", "x", 12)},
				Matches:   []SanctionedAddress{{ListedOn: &listedOn, RemovedAt: &removedAt}},
			},
			wantActive: false,
			wantAfter:  &truth,
		},
		{
			name: "listing date unknown",
			finding: ExposureFinding{
				Direction: ExposureDirectionInbound,
				Path:      []Transfer{transfer("s", "x", 12)},
				Matches:   []SanctionedAddress{{}},
			},
			wantActive: true,
			wantAfter:  nil,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			if got := test.finding.Active(); got != test.wantActive {
				t.Errorf("active = %v, want %v", got, test.wantActive)
			}
			got := test.finding.AfterListing()
			switch {
			case got == nil && test.wantAfter == nil:
			case got == nil || test.wantAfter == nil || *got != *test.wantAfter:
				t.Errorf("after listing = %v, want %v", got, test.wantAfter)
			}
		})
	}
}

func TestIsPooledServiceEntityType(t *testing.T) {
	t.Parallel()

	for _, entityType := range []string{"exchange", "CEX", " bridge ", "dex", "router", "protocol", "marketplace"} {
		if !IsPooledServiceEntityType(entityType) {
			t.Errorf("%q should be a pooled service", entityType)
		}
	}
	for _, entityType := range []string{"", "fund", "treasury", "market_maker", "wallet", "entity", "behavior"} {
		if IsPooledServiceEntityType(entityType) {
			t.Errorf("%q should not be a pooled service", entityType)
		}
	}
}

func TestTransferCounterparts(t *testing.T) {
	t.Parallel()

	transfers := []Transfer{transfer("b", "x", 1), transfer("a", "x", 2), transfer("b", "x", 3)}
	if got := TransferCounterparts(ExposureDirectionInbound, transfers); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("inbound counterparts = %v, want [a b]", got)
	}
	if got := TransferCounterparts(ExposureDirectionOutbound, transfers); !reflect.DeepEqual(got, []string{"x"}) {
		t.Fatalf("outbound counterparts = %v, want [x]", got)
	}
}

// TestExposureTraceMatchesExhaustiveSearch compares the trace with a search
// that tries every walk, on small random graphs. The two must agree on which
// sanctioned addresses are reachable and on the fewest hops to each.
func TestExposureTraceMatchesExhaustiveSearch(t *testing.T) {
	t.Parallel()

	const graphs = 2000
	random := rand.New(rand.NewSource(20261222))
	addresses := []string{"x", "a", "b", "c", "d", "e", "s1", "s2"}
	sanctioned := listed("s1", "s2")
	limits := ExposureLimits{MaxHops: 4, MaxTransfersPerAddress: 1000, MaxAddresses: 1000}

	for graph := 0; graph < graphs; graph++ {
		edges := 6 + random.Intn(13)
		transfers := make([]Transfer, 0, edges)
		for edge := 0; edge < edges; edge++ {
			from := addresses[random.Intn(len(addresses))]
			to := addresses[random.Intn(len(addresses))]
			if from == to {
				continue
			}
			candidate := transfer(from, to, 1+random.Intn(12))
			candidate.TxHash = fmt.Sprintf("0x%d-%d", graph, edge)
			transfers = append(transfers, candidate)
		}

		for _, direction := range []ExposureDirection{ExposureDirectionInbound, ExposureDirectionOutbound} {
			trace := runExposureTrace("x", direction, limits, transfers, sanctioned, nil)

			got := map[string]int{}
			for _, finding := range trace.Findings() {
				got[finding.Address] = finding.Hops
				assertValidExposurePath(t, direction, "x", finding)
			}
			want := exhaustiveExposure("x", direction, limits.MaxHops, transfers, sanctioned)

			if !reflect.DeepEqual(got, want) {
				t.Fatalf("graph %d %s: trace found %v, exhaustive search found %v\ntransfers: %s",
					graph, direction, got, want, describeTransfers(transfers))
			}
		}
	}
}

func assertValidExposurePath(t *testing.T, direction ExposureDirection, start string, finding ExposureFinding) {
	t.Helper()

	path := finding.Path
	if len(path) == 0 || len(path) != finding.Hops {
		t.Fatalf("finding %s: hops %d, path length %d", finding.Address, finding.Hops, len(path))
	}
	first, last := path[0].From, path[len(path)-1].To
	if direction == ExposureDirectionInbound && (first != finding.Address || last != start) {
		t.Fatalf("inbound path %s should run from %s to %s", pathString(path), finding.Address, start)
	}
	if direction == ExposureDirectionOutbound && (first != start || last != finding.Address) {
		t.Fatalf("outbound path %s should run from %s to %s", pathString(path), start, finding.Address)
	}
	for index := 1; index < len(path); index++ {
		if path[index-1].To != path[index].From {
			t.Fatalf("path %s is not connected at step %d", pathString(path), index)
		}
		if path[index].ObservedAt.Before(path[index-1].ObservedAt) {
			t.Fatalf("path %s goes back in time at step %d", pathString(path), index)
		}
	}
}

// exhaustiveExposure returns the fewest hops to each sanctioned address over
// every time-ordered walk from start, without any of the trace's bookkeeping.
func exhaustiveExposure(
	start string,
	direction ExposureDirection,
	maxHops int,
	transfers []Transfer,
	sanctioned map[string][]SanctionedAddress,
) map[string]int {
	best := map[string]int{}

	var walk func(address string, bound time.Time, depth int)
	walk = func(address string, bound time.Time, depth int) {
		if depth == maxHops {
			return
		}
		for _, candidate := range transfers {
			near, far := transferEnds(direction, candidate)
			if near != address || far == start {
				continue
			}
			if !bound.IsZero() {
				if direction == ExposureDirectionInbound && candidate.ObservedAt.After(bound) {
					continue
				}
				if direction == ExposureDirectionOutbound && candidate.ObservedAt.Before(bound) {
					continue
				}
			}
			if _, isSanctioned := sanctioned[far]; isSanctioned {
				if hops, found := best[far]; !found || depth+1 < hops {
					best[far] = depth + 1
				}
				continue
			}
			walk(far, candidate.ObservedAt, depth+1)
		}
	}
	walk(start, time.Time{}, 0)

	return best
}

func describeTransfers(transfers []Transfer) string {
	lines := make([]string, 0, len(transfers))
	for _, item := range transfers {
		lines = append(lines, fmt.Sprintf("%s>%s@%s", item.From, item.To, item.ObservedAt.Format("01-02")))
	}
	sort.Strings(lines)
	return fmt.Sprint(lines)
}
