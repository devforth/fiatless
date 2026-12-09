// Package scantest holds test support for scan sources; production code never imports it.
package scantest

import (
	"context"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
)

// Collect reads a whole block into memory, as no production caller may.
func Collect[O any](ctx context.Context, source interface {
	Block(context.Context, uint64, func(O) error) (scan.BlockHeader, error)
}, position uint64) (scan.BlockEnvelope[O], error) {
	var observations []O
	header, err := source.Block(ctx, position, func(observation O) error {
		observations = append(observations, observation)
		return nil
	})
	if err != nil {
		return scan.BlockEnvelope[O]{}, err
	}
	return scan.BlockEnvelope[O]{
		Position: header.Position, Hash: header.Hash, ParentHash: header.ParentHash,
		BlockTime: header.BlockTime, Metadata: header.Metadata, Observations: observations,
	}, nil
}
