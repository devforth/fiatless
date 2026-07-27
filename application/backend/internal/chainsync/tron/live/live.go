// Package live is the Tron instantiation of the chain-neutral canonical
// ingestion lane in chainsync/scan. Everything durable — the lease, the cursor,
// reorg detection and rewind, the atomic checkpoint advance — is shared with
// every other chain; this package owns only Tron's stream name and observation
// type.
package live

import (
	"context"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/chainsync/tron"

	"gorm.io/gorm"
)

// Stream is the durable cursor this lane owns. It is part of the persisted
// checkpoint identity, so it must never change for a deployed network.
//
// Migration 31 taught the withdrawal spend gate every canonical stream, so a
// Tron withdrawal reservation is checkpoint-gated on this name exactly as an
// EVM one is on its own.
const Stream = "live:tron:canonical:v1"

type (
	Scanner          = scan.Scanner[tron.Observation]
	Source           = scan.Source[tron.Observation]
	Decoder          = scan.Decoder[tron.Observation]
	Writer           = scan.Writer
	Config           = scan.Config
	Result           = scan.Result
	Runner           = scan.Runner
	DrainResult      = scan.DrainResult
	ProvisionScanner = scan.ProvisionScanner
)

const (
	OutcomeBlock   = scan.OutcomeBlock
	OutcomeRewound = scan.OutcomeRewound
)

// NewScanner builds the Tron live scanner. The stream is fixed by this package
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
	return scan.NewScanner[tron.Observation](db, source, decoder, writer, config)
}

func ProvisionAll(ctx context.Context, scanners ...ProvisionScanner) ([]Result, error) {
	return scan.ProvisionAll(ctx, scanners...)
}

func Drain(ctx context.Context, runner Runner, maxSteps int) (DrainResult, error) {
	return scan.Drain(ctx, runner, maxSteps)
}
