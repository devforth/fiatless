// Package live survives only as an import path: evmoutbound (worker.go,
// canonical_checkpoint_gate.go) still spells the fence timeout through it.
// Repoint those two imports at scan.ReorgFenceWaitTimeout and delete this
// package.
package live

import "fiatless/internal/chainsync/scan"

// ReorgFenceWaitTimeout is scan.ReorgFenceWaitTimeout.
const ReorgFenceWaitTimeout = scan.ReorgFenceWaitTimeout
