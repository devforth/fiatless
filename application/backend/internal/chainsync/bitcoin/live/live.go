// Package live survives only as an import path: the Bitcoin history adapter
// (internal/historybackfill/bitcoin) still spells the stream as live.Stream.
// Repoint those imports at bitcoin.Stream and delete this package.
package live

import "fiatless/internal/chainsync/bitcoin"

// Stream is bitcoin.Stream.
const Stream = bitcoin.Stream
