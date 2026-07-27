// Package live is the EVM instantiation of the chain-neutral canonical
// ingestion lane in chainsync/scan. It owns exactly what is EVM-specific — the
// stream name and the observation type — and re-exports the rest so EVM call
// sites keep one import.
package live

import (
	"context"

	"fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"

	"gorm.io/gorm"
)

// Stream is the durable cursor this lane owns. It is part of the persisted
// checkpoint identity, so it must never change for a deployed network.
const Stream = "live:evm:canonical:v1"

// ReorgFenceWaitTimeout is the shared upper bound for persisting the scanner's
// pre-rewind spend fence while a previously authorized network send drains.
// EVM outbound worker construction rejects broadcast budgets that do not leave
// its persistence safety margin strictly inside this duration.
const ReorgFenceWaitTimeout = scan.ReorgFenceWaitTimeout

type (
	Scanner            = scan.Scanner[evm.Observation]
	Source             = scan.Source[evm.Observation]
	Decoder            = scan.Decoder[evm.Observation]
	Writer             = scan.Writer
	Config             = scan.Config
	Result             = scan.Result
	Runner             = scan.Runner
	DrainResult        = scan.DrainResult
	ProvisionBoundary  = scan.ProvisionBoundary
	ProvisionPreflight = scan.ProvisionPreflight
	ProvisionScanner   = scan.ProvisionScanner
)

var ErrHalted = scan.ErrHalted

const (
	OutcomeProvisioned = scan.OutcomeProvisioned
	OutcomeNoWork      = scan.OutcomeNoWork
	OutcomeBlock       = scan.OutcomeBlock
	OutcomeRewound     = scan.OutcomeRewound
)

// NewScanner builds the EVM live scanner. The stream is fixed by this package
// rather than accepted from the caller: it is persisted checkpoint identity,
// not a tuning knob.
func NewScanner(
	db *gorm.DB,
	source Source,
	decoder Decoder,
	writer Writer,
	config Config,
) (*Scanner, error) {
	config.Stream = Stream
	return scan.NewScanner[evm.Observation](db, source, decoder, writer, config)
}

func ProvisionAllWithPreflight(
	ctx context.Context,
	preflight ProvisionPreflight,
	scanners ...ProvisionScanner,
) ([]Result, error) {
	return scan.ProvisionAllWithPreflight(ctx, preflight, scanners...)
}

func Drain(ctx context.Context, runner Runner, maxSteps int) (DrainResult, error) {
	return scan.Drain(ctx, runner, maxSteps)
}
