package tron

// Persisted checkpoint identity: never change it on a deployed network.
// The withdrawal gate only sees streams matching ^live:[a-z0-9-]+:canonical:v1$.
const Stream = "live:tron:canonical:v1"

// The schema's absence proofs (tron_chain_time_has_passed) trust a block this far below the scanner's tip.
const AbsenceProofDepth = 64
