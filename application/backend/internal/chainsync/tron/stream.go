package tron

// Stream is the durable cursor Tron's live lane owns. It is persisted
// checkpoint identity, so it must never change for a deployed network.
// The withdrawal admission gate requires a healthy checkpoint whose stream
// matches ^live:[a-z0-9-]+:canonical:v1$; any other name refuses every
// withdrawal.
const Stream = "live:tron:canonical:v1"
