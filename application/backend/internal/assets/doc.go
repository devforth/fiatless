// Package assets constructs canonical, chain-scoped asset identities for
// chain_assets. Keys carry no network identifier (blockchain_id scopes them),
// so every network's native asset is "native". Canonicalization follows the
// protocols' binary identities: lowercase 0x hex for EVM contracts,
// checksum-valid 0x41 Base58Check for TRON, token program plus mint for
// Solana, exact currency bytes plus classic issuer for XRPL.
package assets
