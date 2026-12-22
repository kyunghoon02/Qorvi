package repository

import (
	"context"

	"github.com/qorvi/qorvi/packages/db"
	"github.com/qorvi/qorvi/packages/domain"
)

type SanctionsScreeningRepository interface {
	// FindSanctionedAddresses returns active and removed rows for the given
	// normalized addresses.
	FindSanctionedAddresses(context.Context, []string) ([]domain.SanctionedAddress, error)
	// ReadSanctionsListState returns db.ErrSanctionsListNotSynced when the list
	// has never been stored.
	ReadSanctionsListState(context.Context, string) (domain.SanctionsListState, error)
}

type QueryBackedSanctionsScreeningRepository struct {
	reader db.SanctionsScreeningReader
}

func NewQueryBackedSanctionsScreeningRepository(reader db.SanctionsScreeningReader) *QueryBackedSanctionsScreeningRepository {
	return &QueryBackedSanctionsScreeningRepository{reader: reader}
}

func (r *QueryBackedSanctionsScreeningRepository) FindSanctionedAddresses(
	ctx context.Context,
	addresses []string,
) ([]domain.SanctionedAddress, error) {
	if r == nil || r.reader == nil {
		return nil, db.ErrSanctionsListNotSynced
	}
	return r.reader.FindSanctionedAddresses(ctx, addresses)
}

// ReadSanctionsListState reports "not synced" when no reader is configured.
// Other read models in this package answer with an empty result in that case;
// here an empty result would read as "not on any list", so it must not.
func (r *QueryBackedSanctionsScreeningRepository) ReadSanctionsListState(
	ctx context.Context,
	listSource string,
) (domain.SanctionsListState, error) {
	if r == nil || r.reader == nil {
		return domain.SanctionsListState{}, db.ErrSanctionsListNotSynced
	}
	return r.reader.ReadSanctionsListState(ctx, listSource)
}
