// Package live survives only as an import path: evmsweep, evmoutbound and the
// EVM history adapter still spell these two constants through it. Repoint
// those imports at evm.Stream and scan.ReorgFenceWaitTimeout and delete this
// package.
package live

import (
	"fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
)

const (
	// Stream is evm.Stream.
	Stream = evm.Stream
	// ReorgFenceWaitTimeout is scan.ReorgFenceWaitTimeout: the upper bound for
	// persisting the scanner's pre-rewind spend fence while an authorized
	// network send drains. Outbound worker construction rejects broadcast
	// budgets that do not leave their persistence margin strictly inside it.
	ReorgFenceWaitTimeout = scan.ReorgFenceWaitTimeout
)
