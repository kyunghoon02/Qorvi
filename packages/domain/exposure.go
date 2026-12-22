package domain

import (
	"sort"
	"strings"
	"time"
)

// ExposureDirection says which way a trace follows transfers.
type ExposureDirection string

const (
	// ExposureDirectionInbound traces where the address's funds came from:
	// sanctioned address -> ... -> address.
	ExposureDirectionInbound ExposureDirection = "inbound"
	// ExposureDirectionOutbound traces where the address's funds went:
	// address -> ... -> sanctioned address.
	ExposureDirectionOutbound ExposureDirection = "outbound"
)

// MaxExposureHops is the deepest trace a caller may ask for.
const MaxExposureHops = 5

const (
	// ExposureTruncatedStartTransferLimit: the traced address has more
	// transfers than the per-address limit, so only the most recent ones
	// (inbound) or the earliest ones (outbound) were followed.
	ExposureTruncatedStartTransferLimit = "start_address_transfer_limit"
	// ExposureTruncatedAddressBudget: the trace reached the address budget and
	// left some addresses unvisited.
	ExposureTruncatedAddressBudget = "address_budget"
)

// Transfer is one movement of value between two addresses. Addresses are in
// the normalized form produced by NormalizeScreeningAddress.
type Transfer struct {
	From         string
	To           string
	TxHash       string
	ObservedAt   time.Time
	Amount       string
	TokenSymbol  string
	TokenAddress string
}

// ExposureLimits bounds the work of one trace.
type ExposureLimits struct {
	// MaxHops is the longest path, counted in transfers.
	MaxHops int
	// MaxTransfersPerAddress is how many transfers of one address are followed.
	// An address on the path with more than this is treated as a high-activity
	// address and is not followed further.
	MaxTransfersPerAddress int
	// MaxAddresses is how many addresses a trace may visit, not counting the
	// one it starts from.
	MaxAddresses int
}

// DefaultExposureLimits returns the limits used when the caller sets none.
func DefaultExposureLimits() ExposureLimits {
	return ExposureLimits{MaxHops: 3, MaxTransfersPerAddress: 100, MaxAddresses: 300}
}

func (l ExposureLimits) normalized() ExposureLimits {
	defaults := DefaultExposureLimits()
	if l.MaxHops <= 0 {
		l.MaxHops = defaults.MaxHops
	}
	if l.MaxHops > MaxExposureHops {
		l.MaxHops = MaxExposureHops
	}
	if l.MaxTransfersPerAddress <= 0 {
		l.MaxTransfersPerAddress = defaults.MaxTransfersPerAddress
	}
	if l.MaxAddresses <= 0 {
		l.MaxAddresses = defaults.MaxAddresses
	}
	return l
}

// ExposureFrontierEntry is an address whose transfers the trace needs next.
type ExposureFrontierEntry struct {
	Address string
	// Bound limits which transfers can continue the path. Inbound traces need
	// transfers at or before it, outbound traces at or after it. The zero value
	// means any time.
	Bound time.Time
}

// ExposureHop is what the caller read for the current frontier.
type ExposureHop struct {
	// Transfers that touch a frontier address in the direction of the trace.
	Transfers []Transfer
	// Sanctioned holds sanctions list rows by normalized address, for the far
	// end of the transfers.
	Sanctioned map[string][]SanctionedAddress
	// EntityTypes holds the known entity types of an address, for the far end
	// of the transfers.
	EntityTypes map[string][]string
}

// ExposureFinding is a path between the traced address and an address on the
// sanctions list.
type ExposureFinding struct {
	Direction ExposureDirection
	// Address is the sanctioned address the path ends at (inbound: starts at).
	Address string
	Hops    int
	// Path lists the transfers in the order the value moved.
	Path    []Transfer
	Matches []SanctionedAddress
	// MaxAmount is the most value that can have moved between the sanctioned
	// address and the traced address over the transfers the trace followed,
	// by whatever route. It is nil when that cannot be said; see
	// exposureMaxFlow.
	MaxAmount *ExposureTokenAmount
}

// Active reports whether the address is on the current publication.
func (f ExposureFinding) Active() bool {
	for _, match := range f.Matches {
		if match.Active() {
			return true
		}
	}
	return false
}

// AfterListing reports whether the transfer that touches the sanctioned
// address happened on or after the day it was listed. It returns nil when the
// listing date is unknown.
func (f ExposureFinding) AfterListing() *bool {
	if len(f.Path) == 0 {
		return nil
	}
	var listedOn *time.Time
	for _, match := range f.Matches {
		if match.ListedOn == nil {
			continue
		}
		if listedOn == nil || match.ListedOn.Before(*listedOn) {
			listedOn = match.ListedOn
		}
	}
	if listedOn == nil {
		return nil
	}

	touching := f.Path[0]
	if f.Direction == ExposureDirectionOutbound {
		touching = f.Path[len(f.Path)-1]
	}
	after := !touching.ObservedAt.UTC().Before(listedOn.UTC().Truncate(24 * time.Hour))
	return &after
}

// ExposureServiceStop is an address the trace reached and did not follow
// because it belongs to a service that pools the funds of many users.
type ExposureServiceStop struct {
	Address    string
	EntityType string
}

// ExposureCoverage says how much of the graph a trace looked at. A trace that
// finds nothing is only as strong as its coverage.
type ExposureCoverage struct {
	Direction           ExposureDirection
	HopsSearched        int
	AddressesVisited    int
	TransfersExamined   int
	StoppedAtServices   []ExposureServiceStop
	SkippedHighActivity []string
	Truncated           bool
	TruncationReasons   []string
}

// IsPooledServiceEntityType reports whether an entity type stands for a
// service that mixes the funds of many users in one address. Value that goes
// into such an address cannot be attributed to what comes out, so a trace
// stops there.
func IsPooledServiceEntityType(entityType string) bool {
	switch strings.ToLower(strings.TrimSpace(entityType)) {
	case "exchange", "cex", "bridge", "dex", "router", "protocol", "marketplace":
		return true
	default:
		return false
	}
}

// TransferCounterparts returns the far-end addresses of the transfers, seen
// from a trace in the given direction, sorted and without duplicates.
func TransferCounterparts(direction ExposureDirection, transfers []Transfer) []string {
	seen := make(map[string]struct{}, len(transfers))
	for _, transfer := range transfers {
		_, far := transferEnds(direction, transfer)
		if far != "" {
			seen[far] = struct{}{}
		}
	}
	addresses := make([]string, 0, len(seen))
	for address := range seen {
		addresses = append(addresses, address)
	}
	sort.Strings(addresses)
	return addresses
}

// ExposureTrace walks the transfer graph outward from one address, one hop at
// a time, and records every path that reaches a sanctioned address.
//
// It holds the rules and no I/O. The caller reads the transfers of Frontier,
// looks up the far ends, and passes the result to Advance, until Frontier is
// empty.
//
// A path must be possible in time. For an inbound trace, value that reached
// an address after the address had already paid onward cannot have been part
// of that payment, so each hop further back must not be later than the hop
// before it. An outbound trace applies the same rule forward.
type ExposureTrace struct {
	start     string
	direction ExposureDirection
	limits    ExposureLimits

	round    int
	nodes    map[string]*exposureNode
	frontier []string
	// followed is every transfer the trace accepted while expanding an
	// address, once each. It is the graph the amounts are computed over.
	followed     []Transfer
	followedSeen map[exposureTransferKey]struct{}

	findings map[string]ExposureFinding
	coverage ExposureCoverage
	stopped  map[string]string
	skipped  map[string]struct{}
	reasons  map[string]struct{}
}

type exposureNode struct {
	// bound is the most permissive time limit known for continuing the path
	// through this address. Zero means any time (the start address).
	bound time.Time
	// path is the transfers from the start address to this one, in the order
	// the trace walked them.
	path []Transfer
}

// NewExposureTrace starts a trace at a normalized address.
func NewExposureTrace(start string, direction ExposureDirection, limits ExposureLimits) *ExposureTrace {
	if direction != ExposureDirectionOutbound {
		direction = ExposureDirectionInbound
	}
	return &ExposureTrace{
		start:     start,
		direction: direction,
		limits:    limits.normalized(),
		nodes:     map[string]*exposureNode{start: {}},
		frontier:  []string{start},

		followedSeen: map[exposureTransferKey]struct{}{},
		findings:     map[string]ExposureFinding{},
		coverage:     ExposureCoverage{Direction: direction},
		stopped:      map[string]string{},
		skipped:      map[string]struct{}{},
		reasons:      map[string]struct{}{},
	}
}

// Limits returns the limits in effect, after defaults and caps.
func (t *ExposureTrace) Limits() ExposureLimits {
	return t.limits
}

// Frontier returns the addresses whose transfers are needed next. It is empty
// when the trace is finished.
func (t *ExposureTrace) Frontier() []ExposureFrontierEntry {
	if t.round >= t.limits.MaxHops {
		return nil
	}
	entries := make([]ExposureFrontierEntry, 0, len(t.frontier))
	for _, address := range t.frontier {
		entries = append(entries, ExposureFrontierEntry{Address: address, Bound: t.nodes[address].bound})
	}
	return entries
}

// Advance applies one hop: the transfers of the current frontier and what is
// known about their far ends.
func (t *ExposureTrace) Advance(hop ExposureHop) {
	if t.round >= t.limits.MaxHops || len(t.frontier) == 0 {
		t.frontier = nil
		return
	}
	t.round++
	t.coverage.HopsSearched = t.round

	// The addresses expanded in this round are read as they stood when the
	// round began. A better bound found for one of them during the round takes
	// effect in the next round, so every path recorded in round n has exactly
	// n transfers.
	current := make(map[string]exposureNode, len(t.frontier))
	for _, address := range t.frontier {
		current[address] = *t.nodes[address]
	}

	grouped := t.groupByNearEnd(hop.Transfers, current)
	next := map[string]struct{}{}

	for _, near := range t.frontier {
		transfers := grouped[near]
		t.coverage.TransfersExamined += len(transfers)

		if len(transfers) > t.limits.MaxTransfersPerAddress {
			if near != t.start {
				t.skipped[near] = struct{}{}
				continue
			}
			transfers = transfers[:t.limits.MaxTransfersPerAddress]
			t.reasons[ExposureTruncatedStartTransferLimit] = struct{}{}
		}
		t.follow(transfers)

		for _, transfer := range transfers {
			_, far := transferEnds(t.direction, transfer)
			if far == "" || far == near || far == t.start {
				continue
			}

			if matches := hop.Sanctioned[far]; len(matches) > 0 {
				if _, found := t.findings[far]; !found {
					t.findings[far] = ExposureFinding{
						Direction: t.direction,
						Address:   far,
						Hops:      t.round,
						Path:      t.flowOrder(appendTransfer(current[near].path, transfer)),
						Matches:   append([]SanctionedAddress{}, matches...),
					}
				}
				continue
			}

			if entityType, pooled := pooledServiceType(hop.EntityTypes[far]); pooled {
				t.stopped[far] = entityType
				continue
			}

			node, visited := t.nodes[far]
			switch {
			case !visited:
				if len(t.nodes)-1 >= t.limits.MaxAddresses {
					t.reasons[ExposureTruncatedAddressBudget] = struct{}{}
					continue
				}
				t.nodes[far] = &exposureNode{
					bound: transfer.ObservedAt,
					path:  appendTransfer(current[near].path, transfer),
				}
				next[far] = struct{}{}
			case t.morePermissive(transfer.ObservedAt, node.bound):
				// The address is already known, but this transfer allows
				// transfers the earlier bound ruled out. Follow it again.
				node.bound = transfer.ObservedAt
				node.path = appendTransfer(current[near].path, transfer)
				next[far] = struct{}{}
			}
		}
	}

	t.frontier = t.frontier[:0]
	for address := range next {
		t.frontier = append(t.frontier, address)
	}
	sort.Strings(t.frontier)
}

// Findings returns the paths found so far, nearest first.
//
// Each finding carries the most value that can have moved between its
// sanctioned address and the start address. A trace that a limit cut short
// has not read every transfer on the way, so it reports no amounts: a number
// computed from part of the transfers could be too low.
func (t *ExposureTrace) Findings() []ExposureFinding {
	findings := make([]ExposureFinding, 0, len(t.findings))
	for _, finding := range t.findings {
		if len(t.reasons) == 0 {
			source, sink := finding.Address, t.start
			if t.direction == ExposureDirectionOutbound {
				source, sink = t.start, finding.Address
			}
			finding.MaxAmount = exposureMaxFlow(t.followed, source, sink)
		}
		findings = append(findings, finding)
	}
	sort.Slice(findings, func(i, j int) bool {
		if findings[i].Hops != findings[j].Hops {
			return findings[i].Hops < findings[j].Hops
		}
		return findings[i].Address < findings[j].Address
	})
	return findings
}

// Coverage returns how much the trace looked at.
func (t *ExposureTrace) Coverage() ExposureCoverage {
	coverage := t.coverage
	coverage.AddressesVisited = len(t.nodes) - 1

	coverage.StoppedAtServices = make([]ExposureServiceStop, 0, len(t.stopped))
	for address, entityType := range t.stopped {
		coverage.StoppedAtServices = append(coverage.StoppedAtServices, ExposureServiceStop{Address: address, EntityType: entityType})
	}
	sort.Slice(coverage.StoppedAtServices, func(i, j int) bool {
		return coverage.StoppedAtServices[i].Address < coverage.StoppedAtServices[j].Address
	})

	coverage.SkippedHighActivity = make([]string, 0, len(t.skipped))
	for address := range t.skipped {
		coverage.SkippedHighActivity = append(coverage.SkippedHighActivity, address)
	}
	sort.Strings(coverage.SkippedHighActivity)

	coverage.TruncationReasons = make([]string, 0, len(t.reasons))
	for reason := range t.reasons {
		coverage.TruncationReasons = append(coverage.TruncationReasons, reason)
	}
	sort.Strings(coverage.TruncationReasons)
	coverage.Truncated = len(coverage.TruncationReasons) > 0

	return coverage
}

// groupByNearEnd keeps the transfers that can continue a path from a frontier
// address, without duplicates, ordered so that the transfers closest in time
// to the bound come first.
func (t *ExposureTrace) groupByNearEnd(transfers []Transfer, current map[string]exposureNode) map[string][]Transfer {
	seen := make(map[exposureTransferKey]struct{}, len(transfers))
	grouped := make(map[string][]Transfer, len(current))

	for _, transfer := range transfers {
		near, _ := transferEnds(t.direction, transfer)
		node, expanding := current[near]
		if !expanding || !t.withinBound(transfer.ObservedAt, node.bound) {
			continue
		}
		key := newExposureTransferKey(transfer)
		if _, duplicate := seen[key]; duplicate {
			continue
		}
		seen[key] = struct{}{}
		grouped[near] = append(grouped[near], transfer)
	}

	for near := range grouped {
		list := grouped[near]
		sort.SliceStable(list, func(i, j int) bool {
			if !list[i].ObservedAt.Equal(list[j].ObservedAt) {
				if t.direction == ExposureDirectionOutbound {
					return list[i].ObservedAt.Before(list[j].ObservedAt)
				}
				return list[i].ObservedAt.After(list[j].ObservedAt)
			}
			if list[i].TxHash != list[j].TxHash {
				return list[i].TxHash < list[j].TxHash
			}
			if list[i].From != list[j].From {
				return list[i].From < list[j].From
			}
			return list[i].To < list[j].To
		})
	}
	return grouped
}

// follow remembers the transfers of an expanded address. An address can be
// expanded again when a later round finds a wider time bound for it, and the
// second read repeats the first, so each transfer is kept once.
func (t *ExposureTrace) follow(transfers []Transfer) {
	for _, transfer := range transfers {
		key := newExposureTransferKey(transfer)
		if _, known := t.followedSeen[key]; known {
			continue
		}
		t.followedSeen[key] = struct{}{}
		t.followed = append(t.followed, transfer)
	}
}

// withinBound reports whether a transfer at observedAt can continue a path
// whose next transfer toward the start address happened at bound.
func (t *ExposureTrace) withinBound(observedAt time.Time, bound time.Time) bool {
	if bound.IsZero() {
		return true
	}
	if t.direction == ExposureDirectionOutbound {
		return !observedAt.Before(bound)
	}
	return !observedAt.After(bound)
}

// morePermissive reports whether candidate allows transfers that bound rules
// out: a later limit for an inbound trace, an earlier one for an outbound.
func (t *ExposureTrace) morePermissive(candidate time.Time, bound time.Time) bool {
	if bound.IsZero() {
		return false
	}
	if t.direction == ExposureDirectionOutbound {
		return candidate.Before(bound)
	}
	return candidate.After(bound)
}

// flowOrder turns a walked path into the order the value moved. An inbound
// trace walks against the flow, so its path is reversed.
func (t *ExposureTrace) flowOrder(walked []Transfer) []Transfer {
	if t.direction == ExposureDirectionOutbound {
		return walked
	}
	ordered := make([]Transfer, len(walked))
	for index, transfer := range walked {
		ordered[len(walked)-1-index] = transfer
	}
	return ordered
}

// exposureTransferKey tells one transfer from another. The same transfer is
// stored once for each of its two wallets, so the store can return it twice.
type exposureTransferKey struct {
	txHash, from, to, token, amount string
}

func newExposureTransferKey(transfer Transfer) exposureTransferKey {
	return exposureTransferKey{transfer.TxHash, transfer.From, transfer.To, transfer.TokenAddress, transfer.Amount}
}

// transferEnds returns the end of a transfer that is nearer to the start
// address and the end that is farther from it.
func transferEnds(direction ExposureDirection, transfer Transfer) (near string, far string) {
	if direction == ExposureDirectionOutbound {
		return transfer.From, transfer.To
	}
	return transfer.To, transfer.From
}

func appendTransfer(path []Transfer, transfer Transfer) []Transfer {
	extended := make([]Transfer, len(path), len(path)+1)
	copy(extended, path)
	return append(extended, transfer)
}

func pooledServiceType(entityTypes []string) (string, bool) {
	for _, entityType := range entityTypes {
		if IsPooledServiceEntityType(entityType) {
			return strings.ToLower(strings.TrimSpace(entityType)), true
		}
	}
	return "", false
}
