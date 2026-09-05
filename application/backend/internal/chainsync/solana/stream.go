package solana

// Stream is the durable cursor Solana's live lane owns. It is persisted
// checkpoint identity, so it must never change for a deployed network.
//
// Migration 31 gates every withdrawal reservation on a healthy canonical
// checkpoint whose stream matches ^live:[a-z0-9-]+:canonical:v1$; a name
// outside that pattern would silently un-gate every Solana withdrawal.
const Stream = "live:solana:canonical:v1"
