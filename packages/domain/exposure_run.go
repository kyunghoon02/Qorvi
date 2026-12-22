package domain

import "context"

// ExposureSource is what a trace reads from. The domain package states what
// it needs; storage packages provide it.
type ExposureSource interface {
	// ExposureTransfers returns, for each frontier address, up to limit
	// transfers within its time bound, nearest in time first.
	ExposureTransfers(ctx context.Context, direction ExposureDirection, frontier []ExposureFrontierEntry, limit int) ([]Transfer, error)
	// SanctionedAddresses returns the list rows, active and removed, for the
	// given addresses. Addresses never listed are absent.
	SanctionedAddresses(ctx context.Context, addresses []string) (map[string][]SanctionedAddress, error)
	// AddressEntityTypes returns the entity types known for the given
	// addresses. Addresses without one are absent.
	AddressEntityTypes(ctx context.Context, addresses []string) (map[string][]string, error)
}

// RunExposureTrace feeds one trace from source until the trace has nothing
// left to ask for. Each round is three reads: the transfers of the frontier,
// then the sanctions list and the entity types for the addresses at the other
// end of those transfers. The API and the risk scan worker both trace through
// here, so they cannot drift apart.
func RunExposureTrace(
	ctx context.Context,
	source ExposureSource,
	start string,
	direction ExposureDirection,
	limits ExposureLimits,
) (*ExposureTrace, error) {
	trace := NewExposureTrace(start, direction, limits)
	// One more than the limit, so the trace can tell "at the limit" from
	// "over it".
	readLimit := trace.Limits().MaxTransfersPerAddress + 1

	for {
		frontier := trace.Frontier()
		if len(frontier) == 0 {
			return trace, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		transfers, err := source.ExposureTransfers(ctx, direction, frontier, readLimit)
		if err != nil {
			return nil, err
		}
		counterparts := TransferCounterparts(direction, transfers)

		sanctioned, err := source.SanctionedAddresses(ctx, counterparts)
		if err != nil {
			return nil, err
		}
		entityTypes, err := source.AddressEntityTypes(ctx, counterparts)
		if err != nil {
			return nil, err
		}

		trace.Advance(ExposureHop{Transfers: transfers, Sanctioned: sanctioned, EntityTypes: entityTypes})
	}
}
