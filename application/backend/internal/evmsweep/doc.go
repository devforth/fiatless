// Package evmsweep owns durable sweep planning, signing and settlement for
// every account-model chain; the tables are chain-neutral and ProtocolProfile
// carries the per-family shapes (docs/adr/0010-chain-neutral-sweep-lane.md).
// Node adapters, signing paths and intent sidecars are per family. A signed
// sweep exits unsent on two proofs: rejected before its send (any family) or
// expired without inclusion, which only Tron's sidecar lets the schema read.
//
// Query rules: never lower() an address by habit (a silent no-match on
// base58check; use ProtocolProfile.addressExpression and comparableAddress),
// and never cast runtime.reference to an integer (22P02 on Tron; use chainIDFrom).
package evmsweep
