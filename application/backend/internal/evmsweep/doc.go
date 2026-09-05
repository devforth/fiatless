// Package evmsweep owns durable sweep planning, signing and settlement for
// every account-model chain; the tables are chain-neutral and ProtocolProfile
// carries the per-family shapes (docs/adr/0010-chain-neutral-sweep-lane.md).
// Node adapters, signing paths and intent sidecars are per family. Only Tron
// can exit a signed-but-never-included sweep, because only its sidecar's
// expiration is a no-send proof the schema reads (chainLane.provesExpiryUnsent).
//
// Query rules: never lower() an address by habit (a silent no-match on
// base58check; use ProtocolProfile.addressExpression and comparableAddress),
// and never cast runtime.reference to an integer (22P02 on Tron; use chainIDFrom).
package evmsweep
