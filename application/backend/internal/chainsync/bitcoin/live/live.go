// Package live is the Bitcoin instantiation of the chain-neutral canonical
// ingestion lane in chainsync/scan. Everything durable — the lease, the cursor,
// reorg detection and rewind, the atomic checkpoint advance — is shared with
// every other chain; this package owns only Bitcoin's stream name and
// observation type.
package live

import (
	"context"

	"fiatless/internal/chainsync/bitcoin"
	"fiatless/internal/chainsync/scan"

	"gorm.io/gorm"
)

// Stream is the durable cursor this lane owns. It is part of the persisted
// checkpoint identity, so it must never change for a deployed network.
//
// Migration 31 taught the withdrawal spend gate every canonical stream by
// matching ^live:[a-z0-9-]+:canonical:v1$, so a Bitcoin withdrawal reservation
// is checkpoint-gated on this name exactly as an EVM one is on its own. A name
// outside that pattern would un-gate every Bitcoin withdrawal, silently.
const Stream = "live:bitcoin:canonical:v1"

type (
	Scanner            = scan.Scanner[bitcoin.Observation]
	Source             = scan.Source[bitcoin.Observation]
	Decoder            = scan.Decoder[bitcoin.Observation]
	Writer             = scan.Writer
	Config             = scan.Config
	Result             = scan.Result
	Runner             = scan.Runner
	DrainResult        = scan.DrainResult
	ProvisionBoundary  = scan.ProvisionBoundary
	ProvisionPreflight = scan.ProvisionPreflight
	ProvisionScanner   = scan.ProvisionScanner
)

const (
	OutcomeBlock   = scan.OutcomeBlock
	OutcomeRewound = scan.OutcomeRewound
)

// NewScanner builds the Bitcoin live scanner. The stream is fixed by this
// package rather than accepted from the caller: it is persisted checkpoint
// identity, not a tuning knob.
func NewScanner(
	db *gorm.DB,
	source Source,
	decoder Decoder,
	writer Writer,
	config Config,
) (*Scanner, error) {
	config.Stream = Stream
	return scan.NewScanner[bitcoin.Observation](db, source, decoder, writer, config)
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
