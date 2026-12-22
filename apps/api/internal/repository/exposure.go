package repository

import (
	"context"
	"errors"

	"github.com/qorvi/qorvi/packages/db"
	"github.com/qorvi/qorvi/packages/domain"
)

// ErrExposureGraphUnavailable means there is no transfer data to trace over.
var ErrExposureGraphUnavailable = errors.New("transfer data is not available")

type ExposureGraphRepository interface {
	// ReadExposureTransfers returns the transfers that can continue a trace
	// from each frontier address, at most limit from each side of the data.
	ReadExposureTransfers(
		ctx context.Context,
		chain domain.Chain,
		direction domain.ExposureDirection,
		frontier []domain.ExposureFrontierEntry,
		limit int,
	) ([]domain.Transfer, error)
	// ReadAddressEntityTypes returns the entity types known for each address.
	ReadAddressEntityTypes(ctx context.Context, chain domain.Chain, addresses []string) (map[string][]string, error)
}

type QueryBackedExposureGraphRepository struct {
	reader db.ExposureGraphReader
}

func NewQueryBackedExposureGraphRepository(reader db.ExposureGraphReader) *QueryBackedExposureGraphRepository {
	return &QueryBackedExposureGraphRepository{reader: reader}
}

// ReadExposureTransfers fails when no reader is configured. An empty result
// would make every trace end with "nothing found", which is a claim about the
// data, not about its absence.
func (r *QueryBackedExposureGraphRepository) ReadExposureTransfers(
	ctx context.Context,
	chain domain.Chain,
	direction domain.ExposureDirection,
	frontier []domain.ExposureFrontierEntry,
	limit int,
) ([]domain.Transfer, error) {
	if r == nil || r.reader == nil {
		return nil, ErrExposureGraphUnavailable
	}
	return r.reader.ReadExposureTransfers(ctx, chain, direction, frontier, limit)
}

func (r *QueryBackedExposureGraphRepository) ReadAddressEntityTypes(
	ctx context.Context,
	chain domain.Chain,
	addresses []string,
) (map[string][]string, error) {
	if r == nil || r.reader == nil {
		return nil, ErrExposureGraphUnavailable
	}
	return r.reader.ReadAddressEntityTypes(ctx, chain, addresses)
}
