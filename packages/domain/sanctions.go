package domain

import (
	"regexp"
	"sort"
	"strings"
	"time"
)

// SanctionsListOFACSDN identifies the OFAC Specially Designated Nationals list.
const SanctionsListOFACSDN = "ofac_sdn"

// AddressFamily groups address formats that share one lookup key.
type AddressFamily string

const (
	// AddressFamilyEVM covers 20-byte hex addresses. The same key is valid on
	// every EVM chain, so an address published under ETH, USDT, USDC, ARB or
	// BSC is matched regardless of the asset it was listed for.
	AddressFamilyEVM AddressFamily = "evm"
	// AddressFamilyOther covers every other format (Bitcoin, Tron, ...). These
	// are stored exactly as published because their encodings are case-sensitive.
	AddressFamilyOther AddressFamily = "other"
)

var evmAddressPattern = regexp.MustCompile(`^0[xX][0-9a-fA-F]{40}$`)

// NormalizeScreeningAddress returns the key an address is stored and looked up
// by. EVM addresses are lowercased because their mixed-case form is only a
// checksum; other formats are left untouched.
func NormalizeScreeningAddress(raw string) (string, AddressFamily) {
	trimmed := strings.TrimSpace(raw)
	if evmAddressPattern.MatchString(trimmed) {
		return strings.ToLower(trimmed), AddressFamilyEVM
	}
	return trimmed, AddressFamilyOther
}

// SanctionedAddress is one digital currency address published on a sanctions
// list for one listed party. RemovedAt is set when a later publication of the
// list no longer contains the address; the row is kept as history.
type SanctionedAddress struct {
	ListSource    string
	EntityUID     string
	EntityName    string
	EntityType    string
	Programs      []string
	ListedOn      *time.Time
	AssetSymbol   string
	Address       string
	AddressRaw    string
	AddressFamily AddressFamily
	FirstSeenAt   time.Time
	RemovedAt     *time.Time
}

// Active reports whether the address is on the most recently synced list.
func (a SanctionedAddress) Active() bool {
	return a.RemovedAt == nil
}

// Key identifies the address within its list.
func (a SanctionedAddress) Key() SanctionedAddressKey {
	return SanctionedAddressKey{
		EntityUID:   a.EntityUID,
		AssetSymbol: a.AssetSymbol,
		Address:     a.Address,
	}
}

type SanctionedAddressKey struct {
	EntityUID   string
	AssetSymbol string
	Address     string
}

// SanctionsListState describes how current the stored copy of a list is.
// PublishedOn is the date the publisher issued the version that was synced
// last; LastSyncedAt is when that sync ran. A screening result is only as
// current as these two values, so they are returned with every result.
type SanctionsListState struct {
	ListSource      string
	PublishedOn     time.Time
	LastSyncedAt    time.Time
	LastChangedAt   *time.Time
	ActiveAddresses int
}

// SanctionsListSyncPlan is the difference between the stored copy of a list
// and a newly fetched publication.
type SanctionsListSyncPlan struct {
	// Added were never stored before.
	Added []SanctionedAddress
	// Reinstated were stored, marked removed, and are published again.
	Reinstated []SanctionedAddress
	// Updated are still published but their descriptive fields changed.
	Updated []SanctionedAddress
	// Removed are stored as active but missing from the new publication.
	Removed []SanctionedAddress
	// Unchanged counts active rows that are identical in the new publication.
	Unchanged int
	// PreviouslyActive counts rows that were active before the sync.
	PreviouslyActive int
}

// HasChanges reports whether applying the plan would modify any stored row.
func (p SanctionsListSyncPlan) HasChanges() bool {
	return len(p.Added)+len(p.Reinstated)+len(p.Updated)+len(p.Removed) > 0
}

// RemovalRatio is the share of previously active rows the plan would remove.
func (p SanctionsListSyncPlan) RemovalRatio() float64 {
	if p.PreviouslyActive == 0 {
		return 0
	}
	return float64(len(p.Removed)) / float64(p.PreviouslyActive)
}

// PlanSanctionsListSync compares the stored rows of one list with a newly
// fetched publication. It is a pure function: it reads no clock and performs
// no I/O, so every outcome can be covered by table tests.
func PlanSanctionsListSync(existing []SanctionedAddress, incoming []SanctionedAddress) SanctionsListSyncPlan {
	plan := SanctionsListSyncPlan{}

	stored := make(map[SanctionedAddressKey]SanctionedAddress, len(existing))
	for _, row := range existing {
		stored[row.Key()] = row
		if row.Active() {
			plan.PreviouslyActive++
		}
	}

	published := make(map[SanctionedAddressKey]struct{}, len(incoming))
	for _, row := range incoming {
		key := row.Key()
		if _, duplicate := published[key]; duplicate {
			continue
		}
		published[key] = struct{}{}

		previous, known := stored[key]
		switch {
		case !known:
			plan.Added = append(plan.Added, row)
		case !previous.Active():
			plan.Reinstated = append(plan.Reinstated, row)
		case sanctionedAddressDetailsDiffer(previous, row):
			plan.Updated = append(plan.Updated, row)
		default:
			plan.Unchanged++
		}
	}

	for key, row := range stored {
		if !row.Active() {
			continue
		}
		if _, stillPublished := published[key]; !stillPublished {
			plan.Removed = append(plan.Removed, row)
		}
	}

	sortSanctionedAddresses(plan.Added)
	sortSanctionedAddresses(plan.Reinstated)
	sortSanctionedAddresses(plan.Updated)
	sortSanctionedAddresses(plan.Removed)
	return plan
}

func sanctionedAddressDetailsDiffer(left SanctionedAddress, right SanctionedAddress) bool {
	if left.EntityName != right.EntityName ||
		left.EntityType != right.EntityType ||
		left.AddressRaw != right.AddressRaw ||
		left.AddressFamily != right.AddressFamily {
		return true
	}
	if !sameDay(left.ListedOn, right.ListedOn) {
		return true
	}
	return !sameStringSet(left.Programs, right.Programs)
}

func sameDay(left *time.Time, right *time.Time) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.UTC().Format(time.DateOnly) == right.UTC().Format(time.DateOnly)
}

func sameStringSet(left []string, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	a := append([]string(nil), left...)
	b := append([]string(nil), right...)
	sort.Strings(a)
	sort.Strings(b)
	for index := range a {
		if a[index] != b[index] {
			return false
		}
	}
	return true
}

func sortSanctionedAddresses(rows []SanctionedAddress) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].EntityUID != rows[j].EntityUID {
			return rows[i].EntityUID < rows[j].EntityUID
		}
		if rows[i].AssetSymbol != rows[j].AssetSymbol {
			return rows[i].AssetSymbol < rows[j].AssetSymbol
		}
		return rows[i].Address < rows[j].Address
	})
}
