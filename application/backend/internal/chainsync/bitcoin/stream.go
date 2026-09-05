package bitcoin

// Stream is the durable cursor Bitcoin's live lane owns. It is persisted
// checkpoint identity, so it must never change for a deployed network.
// The withdrawal admission gate requires a healthy checkpoint whose stream
// matches ^live:[a-z0-9-]+:canonical:v1$; any other name refuses every
// withdrawal.
const Stream = "live:bitcoin:canonical:v1"
