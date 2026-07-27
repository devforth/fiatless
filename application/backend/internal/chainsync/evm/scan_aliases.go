package evm

import (
	"fiatless/internal/chainsync/scan"
)

// The canonical ingestion envelope is chain-neutral and lives in scan. These
// aliases keep it spelled `evm.Heads`, `evm.DecodedTransaction` and so on at
// every EVM call site: the EVM decoder produces the same canonical shape a
// Tron or Bitcoin decoder will, and only Observation below is EVM's own.
type (
	Head               = scan.Head
	Heads              = scan.Heads
	BlockHeader        = scan.BlockHeader
	BlockEnvelope      = scan.BlockEnvelope[Observation]
	DecodedTransaction = scan.DecodedTransaction
	Event              = scan.Event
	Effect             = scan.Effect
)

// CanonicalTransaction maps this package's decoder output into the shared write
// contract.
var CanonicalTransaction = scan.CanonicalTransaction
