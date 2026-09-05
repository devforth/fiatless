package tron

// Stream is the durable cursor Tron's live lane owns. It is persisted
// checkpoint identity, so it must never change for a deployed network.
//
// Migration 31 gates every withdrawal reservation on a healthy canonical
// checkpoint whose stream matches ^live:[a-z0-9-]+:canonical:v1$; a name
// outside that pattern would silently un-gate every Tron withdrawal.
const Stream = "live:tron:canonical:v1"
