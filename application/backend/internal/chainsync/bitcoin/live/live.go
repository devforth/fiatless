// Package live survives only as an import path: two bitcoinoutbound tests
// (sweep_materialisation_test.go, terminal_accounting_test.go) still spell the
// stream as live.Stream. Repoint those two imports at bitcoin.Stream and delete
// this package.
package live

import "fiatless/internal/chainsync/bitcoin"

// Stream is bitcoin.Stream.
const Stream = bitcoin.Stream
