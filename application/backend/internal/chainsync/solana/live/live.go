// Package live survives only as an import path: the Solana history adapter
// (internal/historybackfill/solana) still spells the stream as live.Stream.
// Repoint those imports at solana.Stream and delete this package.
package live

import "fiatless/internal/chainsync/solana"

// Stream is solana.Stream.
const Stream = solana.Stream
