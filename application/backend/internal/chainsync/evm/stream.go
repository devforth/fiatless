package evm

// Stream is the durable cursor the EVM live lane owns. It is persisted
// checkpoint identity, so it must never change for a deployed network.
const Stream = "live:evm:canonical:v1"
