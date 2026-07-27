// Package live is the Solana instantiation of the chain-neutral canonical
// ingestion lane in chainsync/scan. Everything durable — the lease, the cursor,
// reorg detection and rewind, the atomic checkpoint advance, and the advance
// past a permanently empty position — is shared with every other chain; this
// package owns only Solana's stream name and observation type.
package live

import (
	"context"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/chainsync/solana"

	"gorm.io/gorm"
)

// Stream is the durable cursor this lane owns. It is part of the persisted
// checkpoint identity, so it must never change for a deployed network.
//
// Migration 31 taught the withdrawal spend gate every canonical stream, so a
// Solana withdrawal reservation is checkpoint-gated on this name exactly as an
// EVM one is on its own.
const Stream = "live:solana:canonical:v1"

type (
	Scanner          = scan.Scanner[solana.Observation]
	Source           = scan.Source[solana.Observation]
	Decoder          = scan.Decoder[solana.Observation]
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
	// OutcomeSkipped is ordinary on Solana and rare-to-impossible elsewhere: a
	// slot whose leader produced nothing is empty forever, and the lane advances
	// past it without writing a block row.
	OutcomeSkipped = scan.OutcomeSkipped
)

// NewScanner builds the Solana live scanner. The stream is fixed by this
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
	return scan.NewScanner[solana.Observation](db, source, decoder, writer, config)
}

func ProvisionAll(ctx context.Context, scanners ...ProvisionScanner) ([]Result, error) {
	return scan.ProvisionAll(ctx, scanners...)
}

func Drain(ctx context.Context, runner Runner, maxSteps int) (DrainResult, error) {
	return scan.Drain(ctx, runner, maxSteps)
}
