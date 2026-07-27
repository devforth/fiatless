// Package evmsweep owns durable sweep planning, signing, and settlement.
//
// # The name is a misnomer, and deliberately so
//
// This package serves more than EVM. Migrations 34, 35 and 36 made the sweep
// tables chain-neutral, and ProtocolProfile in protocol.go carries the per-family
// shapes the queries used to hardcode. A rename of the package and its 17 tables
// was proposed and dropped: three of the table renames would have silently moved
// money, and the risk of that is not worth a better name. See
// docs/adr/0010-chain-neutral-sweep-lane.md.
//
// # What is chain-neutral and what is not
//
// Neutral: the schema, the deployment policy (AssetPolicy carries a Namespace),
// and every candidate-selection query. Adding a family means adding a
// ProtocolProfile, not editing nine queries.
//
// NOT neutral: the node interfaces. NativeBalanceRPC, ERC20BalanceRPC and the
// planning networks all require ChainID(context.Context) (*big.Int, error) and
// compare the node's answer against the configured chain id. Tron has no
// eth_chainId and binds a transaction to a fork through its reference block
// instead, so a Tron sweep needs a per-family node adapter, a TRC-20 transfer
// encoder, and a writer for tron_sweep_transaction_intents before it can run.
//
// Until that sidecar writer exists, migration 36's expired_unsent exit must not
// be enabled for Tron: the exit's no-send proof reads the sidecar's typed
// expiration, so without a writer a Tron sweep could reach 'signing' with no
// legitimate terminal and wedge its fee hold active forever -- and that hold
// feeds both the customer's available-balance projection and the outbound
// solvency gate.
//
// # Two rules worth reading before adding a query here
//
// Do not write lower() on an address by habit. It is a no-op on EVM and silent
// corruption on base58check, where it yields a string that is not an address and
// that no valid address can equal -- so the predicate does not fail loudly, it
// matches nothing. Use ProtocolProfile.addressExpression for the column and
// ProtocolProfile.comparableAddress for the parameter, so both sides agree.
//
// Do not cast runtime.reference to an integer. It raises 22P02 on a Tron
// reference, aborting the transaction with a malformed-input error that names
// neither the chain nor the query. Select it as text and call
// ProtocolProfile.chainIDFrom, which returns zero off EIP-155 -- the same value
// the schema stores there.
package evmsweep
