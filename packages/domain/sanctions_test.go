package domain

import (
	"testing"
	"time"
)

func TestNormalizeScreeningAddress(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		input      string
		wantKey    string
		wantFamily AddressFamily
	}{
		{
			name:       "checksummed evm address is lowercased",
			input:      "0x1CAb8177ACe78b1B6B1c393371F4f2dCAE40CbEB",
			wantKey:    "0x1cab8177ace78b1b6b1c393371f4f2dcae40cbeb",
			wantFamily: AddressFamilyEVM,
		},
		{
			name:       "surrounding whitespace is ignored",
			input:      "  0x252a8bd2319d8a555b872990601221b3a2053bce\n",
			wantKey:    "0x252a8bd2319d8a555b872990601221b3a2053bce",
			wantFamily: AddressFamilyEVM,
		},
		{
			name:       "uppercase prefix is accepted",
			input:      "0X1CAB8177ACE78B1B6B1C393371F4F2DCAE40CBEB",
			wantKey:    "0x1cab8177ace78b1b6b1c393371f4f2dcae40cbeb",
			wantFamily: AddressFamilyEVM,
		},
		{
			name:       "tron address keeps its case",
			input:      "TA3941uFAvmVQxYqrLCXeSVgBTm1aaaaaa",
			wantKey:    "TA3941uFAvmVQxYqrLCXeSVgBTm1aaaaaa",
			wantFamily: AddressFamilyOther,
		},
		{
			name:       "short hex is not treated as evm",
			input:      "0xABCDEF",
			wantKey:    "0xABCDEF",
			wantFamily: AddressFamilyOther,
		},
		{
			name:       "empty input",
			input:      "   ",
			wantKey:    "",
			wantFamily: AddressFamilyOther,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			gotKey, gotFamily := NormalizeScreeningAddress(test.input)
			if gotKey != test.wantKey || gotFamily != test.wantFamily {
				t.Fatalf("NormalizeScreeningAddress(%q) = (%q, %q), want (%q, %q)",
					test.input, gotKey, gotFamily, test.wantKey, test.wantFamily)
			}
		})
	}
}

func TestPlanSanctionsListSync(t *testing.T) {
	t.Parallel()

	listedOn := time.Date(2024, time.March, 5, 0, 0, 0, 0, time.UTC)
	removedAt := time.Date(2025, time.March, 21, 0, 0, 0, 0, time.UTC)

	row := func(uid string, address string) SanctionedAddress {
		return SanctionedAddress{
			ListSource:    SanctionsListOFACSDN,
			EntityUID:     uid,
			EntityName:    "Example Party " + uid,
			EntityType:    "entity",
			Programs:      []string{"CYBER2"},
			ListedOn:      &listedOn,
			AssetSymbol:   "ETH",
			Address:       address,
			AddressRaw:    address,
			AddressFamily: AddressFamilyEVM,
		}
	}
	removed := func(base SanctionedAddress) SanctionedAddress {
		base.RemovedAt = &removedAt
		return base
	}
	withPrograms := func(base SanctionedAddress, programs ...string) SanctionedAddress {
		base.Programs = programs
		return base
	}

	const (
		addressA = "0x00000000000000000000000000000000000000aa"
		addressB = "0x00000000000000000000000000000000000000bb"
		addressC = "0x00000000000000000000000000000000000000cc"
	)

	tests := []struct {
		name                 string
		existing             []SanctionedAddress
		incoming             []SanctionedAddress
		wantAdded            int
		wantReinstated       int
		wantUpdated          int
		wantRemoved          int
		wantUnchanged        int
		wantPreviouslyActive int
		wantHasChanges       bool
	}{
		{
			name:           "first sync adds every published address",
			incoming:       []SanctionedAddress{row("100", addressA), row("100", addressB)},
			wantAdded:      2,
			wantHasChanges: true,
		},
		{
			name:                 "identical publication changes nothing",
			existing:             []SanctionedAddress{row("100", addressA)},
			incoming:             []SanctionedAddress{row("100", addressA)},
			wantUnchanged:        1,
			wantPreviouslyActive: 1,
		},
		{
			name:                 "address missing from the publication is removed",
			existing:             []SanctionedAddress{row("100", addressA), row("100", addressB)},
			incoming:             []SanctionedAddress{row("100", addressA)},
			wantRemoved:          1,
			wantUnchanged:        1,
			wantPreviouslyActive: 2,
			wantHasChanges:       true,
		},
		{
			name:           "removed address published again is reinstated",
			existing:       []SanctionedAddress{removed(row("100", addressA))},
			incoming:       []SanctionedAddress{row("100", addressA)},
			wantReinstated: 1,
			wantHasChanges: true,
		},
		{
			name:     "already removed address stays removed without a change",
			existing: []SanctionedAddress{removed(row("100", addressA))},
		},
		{
			name:                 "changed program list is an update",
			existing:             []SanctionedAddress{row("100", addressA)},
			incoming:             []SanctionedAddress{withPrograms(row("100", addressA), "CYBER2", "DPRK3")},
			wantUpdated:          1,
			wantPreviouslyActive: 1,
			wantHasChanges:       true,
		},
		{
			name:                 "program order alone is not an update",
			existing:             []SanctionedAddress{withPrograms(row("100", addressA), "DPRK3", "CYBER2")},
			incoming:             []SanctionedAddress{withPrograms(row("100", addressA), "CYBER2", "DPRK3")},
			wantUnchanged:        1,
			wantPreviouslyActive: 1,
		},
		{
			name:                 "same address under two parties is tracked per party",
			existing:             []SanctionedAddress{row("100", addressA), row("200", addressA)},
			incoming:             []SanctionedAddress{row("100", addressA)},
			wantRemoved:          1,
			wantUnchanged:        1,
			wantPreviouslyActive: 2,
			wantHasChanges:       true,
		},
		{
			name:           "duplicate rows in one publication are counted once",
			incoming:       []SanctionedAddress{row("100", addressC), row("100", addressC)},
			wantAdded:      1,
			wantHasChanges: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			plan := PlanSanctionsListSync(test.existing, test.incoming)
			if len(plan.Added) != test.wantAdded ||
				len(plan.Reinstated) != test.wantReinstated ||
				len(plan.Updated) != test.wantUpdated ||
				len(plan.Removed) != test.wantRemoved ||
				plan.Unchanged != test.wantUnchanged ||
				plan.PreviouslyActive != test.wantPreviouslyActive {
				t.Fatalf("unexpected plan: added=%d reinstated=%d updated=%d removed=%d unchanged=%d previouslyActive=%d",
					len(plan.Added), len(plan.Reinstated), len(plan.Updated), len(plan.Removed),
					plan.Unchanged, plan.PreviouslyActive)
			}
			if plan.HasChanges() != test.wantHasChanges {
				t.Fatalf("HasChanges() = %v, want %v", plan.HasChanges(), test.wantHasChanges)
			}
		})
	}
}

func TestSanctionsListSyncPlanRemovalRatio(t *testing.T) {
	t.Parallel()

	empty := SanctionsListSyncPlan{}
	if got := empty.RemovalRatio(); got != 0 {
		t.Fatalf("RemovalRatio() on an empty list = %v, want 0", got)
	}

	plan := SanctionsListSyncPlan{
		Removed:          make([]SanctionedAddress, 3),
		PreviouslyActive: 4,
	}
	if got := plan.RemovalRatio(); got != 0.75 {
		t.Fatalf("RemovalRatio() = %v, want 0.75", got)
	}
}
