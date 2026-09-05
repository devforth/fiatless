package xrpl

// Stream is the durable cursor XRPL's live lane owns. It is persisted
// checkpoint identity, so it must never change for a deployed network.
//
// Migration 31 gates every withdrawal reservation on a healthy canonical
// checkpoint whose stream matches ^live:[a-z0-9-]+:canonical:v1$. A name
// outside that pattern is not cosmetic: the network still counts as canonical,
// the gate then finds zero matching checkpoints, and every XRPL withdrawal is
// refused.
const Stream = "live:xrpl:canonical:v1"
