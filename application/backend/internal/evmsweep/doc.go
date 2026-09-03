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
// NOT neutral: the node adapters and the signing paths. The EVM interfaces
// require ChainID(context.Context) (*big.Int, error) and compare the node's
// answer against the configured chain id; Tron binds a transaction to a fork
// through its reference block, Solana through a recent blockhash and XRPL
// through a ledger window, so each family has its own node adapter
// (tron_node.go, solana_node.go, xrpl_node.go), its own signing path and its
// own intent sidecar. All four lanes run; Tron's is enabled in the local stack.
//
// What is still Tron-only is the exit for a signed sweep the network never
// included: protect_evm_sweep_leg_execution proves a no-send from
// tron_sweep_transaction_intents' expiration alone, so only Tron schedules the
// expiry loop (see chainLane.provesExpiryUnsent). A Solana or XRPL sweep whose
// send is refused keeps its fee hold until that trigger learns their proofs.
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
