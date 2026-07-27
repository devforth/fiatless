// Package assets constructs canonical, chain-scoped asset identities for the
// chain_assets table introduced by migration 3.
//
// Asset keys deliberately do not contain a network or blockchain identifier:
// chain_assets scopes them with blockchain_id. Consequently every network's
// native asset has the key "native".
//
// Canonicalization follows the protocols' binary identities, not display
// symbols:
//   - EVM contracts are 20-byte addresses rendered as lowercase 0x-prefixed hex.
//   - TRON contracts are checksum-valid 0x41 Base58Check addresses.
//   - Solana fungible assets include both the token program and mint public key.
//   - XRPL issued currencies include the exact currency bytes and classic issuer.
//
// Protocol references:
//   - EIP-55: https://eips.ethereum.org/EIPS/eip-55
//   - TRON accounts: https://developers.tron.network/docs/account
//   - Solana payments: https://solana.com/docs/payments/how-payments-work
//   - XRPL binary format: https://xrpl.org/docs/references/protocol/binary-format
//   - XRPL basic types: https://xrpl.org/docs/references/protocol/data-types/basic-data-types
package assets
