// Package live is the XRP Ledger instantiation of the chain-neutral canonical
// ingestion lane in chainsync/scan. Everything durable — the lease, the cursor,
// reorg detection and rewind, the atomic checkpoint advance — is shared with
// every other chain; this package owns only XRPL's stream name and observation
// type.
package live

import (
	"context"

	"fiatless/internal/chainsync/scan"
	"fiatless/internal/chainsync/xrpl"

	"gorm.io/gorm"
)

// Stream is the durable cursor this lane owns. It is part of the persisted
// checkpoint identity, so it must never change for a deployed network.
//
// Migration 31 gates every withdrawal reservation on a healthy canonical
// checkpoint whose stream matches ^live:[a-z0-9-]+:canonical:v1$. A name outside
// that pattern is not a cosmetic difference: the network still counts as
// canonical (it has a runtime identity), the gate then finds zero matching
// checkpoints, and every XRPL withdrawal is refused. Spell it wrong the other
// way — no runtime identity and no matching stream — and the gate lets spends
// through with no staleness, lag or halt check at all.
const Stream = "live:xrpl:canonical:v1"

type (
	Scanner          = scan.Scanner[xrpl.Observation]
	Source           = scan.Source[xrpl.Observation]
	Decoder          = scan.Decoder[xrpl.Observation]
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
	OutcomeHalted  = scan.OutcomeHalted
)

// NewScanner builds the XRPL live scanner. The stream is fixed by this package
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
	return scan.NewScanner[xrpl.Observation](db, source, decoder, writer, config)
}

func ProvisionAll(ctx context.Context, scanners ...ProvisionScanner) ([]Result, error) {
	return scan.ProvisionAll(ctx, scanners...)
}

func Drain(ctx context.Context, runner Runner, maxSteps int) (DrainResult, error) {
	return scan.Drain(ctx, runner, maxSteps)
}
