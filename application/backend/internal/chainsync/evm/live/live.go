// Package live survives only as an import path: evmoutbound (worker.go,
// canonical_checkpoint_gate.go) still spells the fence timeout through it.
// Repoint those two imports at scan.ReorgFenceWaitTimeout and delete this
// package.
package live

import "fiatless/internal/chainsync/scan"

// ReorgFenceWaitTimeout is scan.ReorgFenceWaitTimeout: the upper bound for
// persisting the scanner's pre-rewind spend fence while an authorized network
// send drains. Outbound worker construction rejects broadcast budgets that do
// not leave their persistence margin strictly inside it.
const ReorgFenceWaitTimeout = scan.ReorgFenceWaitTimeout
