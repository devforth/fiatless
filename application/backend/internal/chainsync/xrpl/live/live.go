// Package live survives only as an import path: the XRPL history adapter
// (internal/historybackfill/xrpl) still spells the stream as live.Stream.
// Repoint those imports at xrpl.Stream and delete this package.
package live

import "fiatless/internal/chainsync/xrpl"

// Stream is xrpl.Stream.
const Stream = xrpl.Stream
