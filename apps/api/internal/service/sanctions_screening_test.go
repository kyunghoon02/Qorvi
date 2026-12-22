package service

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/qorvi/qorvi/packages/db"
	"github.com/qorvi/qorvi/packages/domain"
)

type fakeSanctionsScreeningRepository struct {
	state    domain.SanctionsListState
	stateErr error
	rows     []domain.SanctionedAddress
	findErr  error
	lookups  [][]string
}

func (f *fakeSanctionsScreeningRepository) FindSanctionedAddresses(_ context.Context, addresses []string) ([]domain.SanctionedAddress, error) {
	f.lookups = append(f.lookups, append([]string{}, addresses...))
	if f.findErr != nil {
		return nil, f.findErr
	}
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

func (f *fakeSanctionsScreeningRepository) ReadSanctionsListState(context.Context, string) (domain.SanctionsListState, error) {
	return f.state, f.stateErr
}

const (
	screeningListedAddress   = "0x00000000000000000000000000000000000000aa"
	screeningDelistedAddress = "0x00000000000000000000000000000000000000bb"
	screeningCleanAddress    = "0x00000000000000000000000000000000000000cc"
)

var screeningTestNow = time.Date(2026, time.December, 19, 12, 0, 0, 0, time.UTC)

func newScreeningTestService(repo *fakeSanctionsScreeningRepository) *SanctionsScreeningService {
	service := NewSanctionsScreeningService(repo)
	service.Now = func() time.Time { return screeningTestNow }
	return service
}

func newScreeningTestRepository() *fakeSanctionsScreeningRepository {
	listedOn := time.Date(2022, time.November, 8, 0, 0, 0, 0, time.UTC)
	firstSeen := time.Date(2026, time.December, 1, 6, 0, 0, 0, time.UTC)
	removedAt := time.Date(2026, time.December, 10, 6, 0, 0, 0, time.UTC)
	changedAt := removedAt

	row := func(uid string, address string, raw string) domain.SanctionedAddress {
		return domain.SanctionedAddress{
			ListSource:    domain.SanctionsListOFACSDN,
			EntityUID:     uid,
			EntityName:    "Example Party " + uid,
			EntityType:    "entity",
			Programs:      []string{"CYBER2"},
			ListedOn:      &listedOn,
			AssetSymbol:   "ETH",
			Address:       address,
			AddressRaw:    raw,
			AddressFamily: domain.AddressFamilyEVM,
			FirstSeenAt:   firstSeen,
		}
	}
	delisted := row("200", screeningDelistedAddress, screeningDelistedAddress)
	delisted.RemovedAt = &removedAt

	return &fakeSanctionsScreeningRepository{
		state: domain.SanctionsListState{
			ListSource:      domain.SanctionsListOFACSDN,
			PublishedOn:     time.Date(2026, time.December, 18, 0, 0, 0, 0, time.UTC),
			LastSyncedAt:    time.Date(2026, time.December, 19, 6, 0, 0, 0, time.UTC),
			LastChangedAt:   &changedAt,
			ActiveAddresses: 1081,
		},
		rows: []domain.SanctionedAddress{
			row("100", screeningListedAddress, "0x00000000000000000000000000000000000000Aa"),
			delisted,
		},
	}
}

func TestSanctionsScreeningServiceScreenAddresses(t *testing.T) {
	t.Parallel()

	repo := newScreeningTestRepository()
	response, err := newScreeningTestService(repo).ScreenAddresses(context.Background(), []string{
		" 0x00000000000000000000000000000000000000AA ",
		screeningDelistedAddress,
		screeningCleanAddress,
		screeningListedAddress,
	})
	if err != nil {
		t.Fatalf("ScreenAddresses returned error: %v", err)
	}

	wantList := ScreeningListInfo{
		Source:          domain.SanctionsListOFACSDN,
		PublishedOn:     "2026-12-18",
		LastSyncedAt:    "2026-12-19T06:00:00Z",
		LastChangedAt:   "2026-12-10T06:00:00Z",
		ActiveAddresses: 1081,
	}
	if response.List != wantList {
		t.Fatalf("list = %+v, want %+v", response.List, wantList)
	}

	gotStatuses := make([]string, 0, len(response.Results))
	for _, result := range response.Results {
		gotStatuses = append(gotStatuses, result.Status)
	}
	wantStatuses := []string{ScreeningStatusListed, ScreeningStatusDelisted, ScreeningStatusNotListed, ScreeningStatusListed}
	if !reflect.DeepEqual(gotStatuses, wantStatuses) {
		t.Fatalf("statuses = %v, want %v (one per input, in input order)", gotStatuses, wantStatuses)
	}

	listed := response.Results[0]
	if listed.Address != "0x00000000000000000000000000000000000000AA" || listed.NormalizedAddress != screeningListedAddress {
		t.Fatalf("a checksummed input must match its lowercase key, got %+v", listed)
	}
	wantMatch := ScreeningMatch{
		ListSource:       domain.SanctionsListOFACSDN,
		EntityUID:        "100",
		EntityName:       "Example Party 100",
		EntityType:       "entity",
		Programs:         []string{"CYBER2"},
		ListedOn:         "2022-11-08",
		AssetSymbol:      "ETH",
		PublishedAddress: "0x00000000000000000000000000000000000000Aa",
		Active:           true,
		FirstSeenAt:      "2026-12-01T06:00:00Z",
	}
	if len(listed.Matches) != 1 || !reflect.DeepEqual(listed.Matches[0], wantMatch) {
		t.Fatalf("matches = %+v, want [%+v]", listed.Matches, wantMatch)
	}

	delisted := response.Results[1]
	if len(delisted.Matches) != 1 || delisted.Matches[0].Active || delisted.Matches[0].RemovedAt != "2026-12-10T06:00:00Z" {
		t.Fatalf("a delisted address keeps its history, got %+v", delisted.Matches)
	}

	clean := response.Results[2]
	if clean.Matches == nil || len(clean.Matches) != 0 {
		t.Fatalf("an unlisted address must return an empty matches array, got %#v", clean.Matches)
	}

	// The same address twice is looked up once.
	if len(repo.lookups) != 1 || len(repo.lookups[0]) != 3 {
		t.Fatalf("lookups = %v, want one lookup of 3 distinct keys", repo.lookups)
	}
}

func TestSanctionsScreeningServiceActiveMatchWinsOverRemovedOne(t *testing.T) {
	t.Parallel()

	repo := newScreeningTestRepository()
	// The delisted address is still listed under another party.
	other := repo.rows[0]
	other.EntityUID = "300"
	other.Address = screeningDelistedAddress
	other.AddressRaw = screeningDelistedAddress
	repo.rows = append(repo.rows, other)

	for _, order := range [][]int{{1, 2}, {2, 1}} {
		ordered := &fakeSanctionsScreeningRepository{state: repo.state, rows: []domain.SanctionedAddress{repo.rows[order[0]], repo.rows[order[1]]}}
		response, err := newScreeningTestService(ordered).ScreenAddresses(context.Background(), []string{screeningDelistedAddress})
		if err != nil {
			t.Fatalf("ScreenAddresses returned error: %v", err)
		}
		if got := response.Results[0]; got.Status != ScreeningStatusListed || len(got.Matches) != 2 {
			t.Fatalf("row order %v: status = %q with %d matches, want listed with 2", order, got.Status, len(got.Matches))
		}
	}
}

func TestSanctionsScreeningServiceRejectsInvalidInput(t *testing.T) {
	t.Parallel()

	tooMany := make([]string, MaxScreeningBatchSize+1)
	for index := range tooMany {
		tooMany[index] = fmt.Sprintf("0x%040x", index+1)
	}

	tests := []struct {
		name      string
		addresses []string
		wantText  string
	}{
		{name: "no addresses", addresses: nil, wantText: "at least one address"},
		{name: "too many addresses", addresses: tooMany, wantText: "at most 100"},
		{name: "empty address", addresses: []string{screeningCleanAddress, "  "}, wantText: "address 2 is empty"},
		{name: "address with a space inside", addresses: []string{"0xabc def"}, wantText: "whitespace"},
		{name: "overlong address", addresses: []string{strings.Repeat("a", 129)}, wantText: "longer than 128"},
		{name: "0x address one character short", addresses: []string{"0x00000000000000000000000000000000000000a"}, wantText: "not a 20-byte hex address"},
		{name: "0x address with a non-hex character", addresses: []string{"0x00000000000000000000000000000000000000zz"}, wantText: "not a 20-byte hex address"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			repo := newScreeningTestRepository()
			_, err := newScreeningTestService(repo).ScreenAddresses(context.Background(), test.addresses)
			if !errors.Is(err, ErrScreeningInvalidRequest) {
				t.Fatalf("error = %v, want ErrScreeningInvalidRequest", err)
			}
			if !strings.Contains(err.Error(), test.wantText) {
				t.Fatalf("error %q should mention %q", err.Error(), test.wantText)
			}
			if len(repo.lookups) != 0 {
				t.Fatal("invalid input must not reach the repository")
			}
		})
	}
}

func TestSanctionsScreeningServiceAcceptsNonEVMAddresses(t *testing.T) {
	t.Parallel()

	repo := newScreeningTestRepository()
	tron := repo.rows[0]
	tron.AssetSymbol = "TRX"
	tron.Address = "TSampleTronAddressForTestsOnlyXXXXX"
	tron.AddressRaw = tron.Address
	tron.AddressFamily = domain.AddressFamilyOther
	repo.rows = append(repo.rows, tron)

	response, err := newScreeningTestService(repo).ScreenAddresses(context.Background(), []string{
		"TSampleTronAddressForTestsOnlyXXXXX",
		"tsampletronaddressfortestsonlyxxxxx",
	})
	if err != nil {
		t.Fatalf("ScreenAddresses returned error: %v", err)
	}
	if response.Results[0].Status != ScreeningStatusListed || response.Results[0].AddressFamily != string(domain.AddressFamilyOther) {
		t.Fatalf("exact non-EVM match expected, got %+v", response.Results[0])
	}
	if response.Results[1].Status != ScreeningStatusNotListed {
		t.Fatalf("non-EVM addresses are case-sensitive, got %+v", response.Results[1])
	}
}

func TestSanctionsScreeningServiceUnavailableWithoutAList(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		repo *fakeSanctionsScreeningRepository
	}{
		{name: "list was never synced", repo: &fakeSanctionsScreeningRepository{stateErr: db.ErrSanctionsListNotSynced}},
		{name: "lookup reports no list", repo: &fakeSanctionsScreeningRepository{findErr: db.ErrSanctionsListNotSynced}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			_, err := newScreeningTestService(test.repo).ScreenAddresses(context.Background(), []string{screeningCleanAddress})
			if !errors.Is(err, ErrScreeningUnavailable) {
				t.Fatalf("error = %v, want ErrScreeningUnavailable", err)
			}
		})
	}

	var nilService *SanctionsScreeningService
	if _, err := nilService.ScreenAddresses(context.Background(), []string{screeningCleanAddress}); !errors.Is(err, ErrScreeningUnavailable) {
		t.Fatalf("nil service: error = %v, want ErrScreeningUnavailable", err)
	}
}

func TestSanctionsScreeningServicePassesThroughStorageErrors(t *testing.T) {
	t.Parallel()

	errStorage := errors.New("connection refused")
	for name, repo := range map[string]*fakeSanctionsScreeningRepository{
		"state read fails": {stateErr: errStorage},
		"lookup fails":     {findErr: errStorage},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := newScreeningTestService(repo).ScreenAddresses(context.Background(), []string{screeningCleanAddress})
			if !errors.Is(err, errStorage) || errors.Is(err, ErrScreeningUnavailable) {
				t.Fatalf("error = %v, want the storage error itself", err)
			}
		})
	}
}

func TestSanctionsScreeningServiceMarksStaleList(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		syncedAgo time.Duration
		wantStale bool
	}{
		{name: "synced this morning", syncedAgo: 6 * time.Hour},
		{name: "synced exactly at the limit", syncedAgo: 72 * time.Hour},
		{name: "synced four days ago", syncedAgo: 96 * time.Hour, wantStale: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			repo := newScreeningTestRepository()
			repo.state.LastSyncedAt = screeningTestNow.Add(-test.syncedAgo)
			response, err := newScreeningTestService(repo).ScreenAddresses(context.Background(), []string{screeningCleanAddress})
			if err != nil {
				t.Fatalf("ScreenAddresses returned error: %v", err)
			}
			if response.List.Stale != test.wantStale {
				t.Fatalf("stale = %v, want %v", response.List.Stale, test.wantStale)
			}
		})
	}
}
