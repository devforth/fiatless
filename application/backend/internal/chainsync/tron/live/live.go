// Package live survives only as an import path: the Tron history adapter
// (internal/historybackfill/tron) still spells the stream as live.Stream.
// Repoint those imports at tron.Stream and delete this package.
package live

import "fiatless/internal/chainsync/tron"

// Stream is tron.Stream.
const Stream = tron.Stream
