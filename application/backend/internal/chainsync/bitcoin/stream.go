package bitcoin

// Persisted checkpoint identity: never change it on a deployed network.
// The withdrawal gate only sees streams matching ^live:[a-z0-9-]+:canonical:v1$.
const Stream = "live:bitcoin:canonical:v1"
