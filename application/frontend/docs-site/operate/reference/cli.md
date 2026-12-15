---
title: "CLI"
---

# CLI

`fiatless <command> [flags]`

With no command, fiatless runs the server. fiatless version prints the release and the commit this binary was built from, as fiatless_build_info does.

Credentials come from API_AUTH_KEYS_JSON and nowhere else; changing or withdrawing one means editing that variable and recreating the api with the new environment. The API limits no request rate of its own: put any limit in front of it.

## Operator actions (each records an audit_events row)

### supersede-reorg-case {#supersede-reorg-case}

End an outbound reorg case whose transaction is not coming back, and lift the account freeze it holds. The payout keeps what it holds. The database refuses a settled payout's case, a transaction back on chain, and an EVM case whose nonce is not proven taken, except a settled payout's transaction back with the other outcome: that payout keeps what it settled. A settled Tron payout whose transaction can land no more (its window closed and the scanner read past it) ends failed (failed_by_operator): the reversal of its settlement stands and the merchant gets payout.failed. A sweep's or a gas top-up's case ends the same way, and no merchant hears of it.

| Flag | Meaning |
|---|---|
| `-case <uuid>` | the outbound_canonical_reorg_cases row |
| `-operator <name>` | who is accountable |
| `-reason <text>` | what was checked, and what it showed |

### settle-payout {#settle-payout}

Rule what a payout's transaction did when the chain shows its transfer short or unclear: one whose settlement is refused, or a failed payout's that a reorg brought back. It then settles on its next cycle: delivered posts the principal and the fee, failed releases the principal and posts the fee. The database refuses a payout the chain settles by itself.

| Flag | Meaning |
|---|---|
| `-withdrawal <uuid>` | the refused withdrawal |
| `-as <outcome>` | delivered \| failed |
| `-operator <name>` | who is accountable |
| `-reason <text>` | what the chain shows, and why it decides |

### fail-spent-payout {#fail-spent-payout}

Fail a Bitcoin payout, queued, broadcast or left signing by a claim whose lease lapsed, one of whose coins a confirmed transaction that is none of its versions spent, so none of them can land (bitcoin_signed_coins_spent_elsewhere). Check on chain first that the transaction did not pay this payout's destination. Both holds and its coins still reserved go back, its cases close, and the merchant gets payout.failed with coins_spent_elsewhere. Refused without such a transaction.

| Flag | Meaning |
|---|---|
| `-withdrawal <uuid>` | the Bitcoin withdrawal |
| `-spender-is-not-this-payout` | you checked that transaction did not pay it |
| `-operator <name>` | who is accountable |
| `-reason <text>` | what was checked, and what it showed |

### settle-spent-payout {#settle-spent-payout}

Confirm a Bitcoin payout, queued, broadcast or left signing by a claim whose lease lapsed, on the confirmed transaction that is none of its versions, spent one of its coins and paid its destination the amount: a version altered in flight, or the payout made by hand. Check on chain first that it is this payout. The ledger counts that transaction's treasury movement once, so both holds go back instead of posting again; its coins no transaction spent go back, its cases close, and the merchant gets payout.confirmed. Refused without such a transaction.

| Flag | Meaning |
|---|---|
| `-withdrawal <uuid>` | the Bitcoin withdrawal |
| `-spender-is-this-payout` | you checked that transaction paid it |
| `-operator <name>` | who is accountable |
| `-reason <text>` | what was checked, and what it showed |

### fill-nonce-gap {#fill-nonce-gap}

Fill an empty treasury nonce below an EVM payout that waits on its own with a zero-value transfer to the treasury. The payout lane signs it once it reads the nonce still empty at the scanner's latest block, and sends it until the nonce is taken. Refused for a nonce the gateway ever signed, or one not below the payout's. A gap at a deposit address below a sweep is refused too: send that address's transaction at the nonce yourself.

| Flag | Meaning |
|---|---|
| `-withdrawal <uuid>` | the payout waiting above the nonce |
| `-nonce <n>` | the empty treasury nonce |
| `-operator <name>` | who is accountable |
| `-reason <text>` | what was checked, and what it showed |

### history {#history}

Show wallet history synchronization state per network, and the wallets whose history failed. A wallet that never reaches 'completed' is silently skipped by every consolidation query.

### history-resume {#history-resume}

Return a failed wallet to the history queue. The running chain module re-enqueues it at a fresh boundary and a new generation.

| Flag | Meaning |
|---|---|
| `-wallet <uuid>` | a wallet id printed by history: a deposit wallet's, or a main wallet's |
| `-operator <name>` | who is accountable |
| `-reason <text>` | why the failure is safe to retry |

### raise-deposit-index {#raise-deposit-index}

Hand out the network's next deposit address above this index, and on every network that derives from the same seed and path (EVM networks on one seed), whose addresses at an index are one address: for a seed that handed out addresses before this install. It only raises. During a point-in-time recovery use recovery-index-floor.

| Flag | Meaning |
|---|---|
| `-network <uuid>` | network id |
| `-index <n>` | the highest index handed out or used on the seed |
| `-operator <name>` | who is accountable |
| `-reason <text>` | where the number comes from |

### approve-xrpl-issuer {#approve-xrpl-issuer}

State that this deployment will hold an XRPL issuer's paper. Required before any of that issuer's currencies can be admitted.

| Flag | Meaning |
|---|---|
| `-network <uuid>` | network id |
| `-issuer <address>` | the issuer's exact classic address |
| `-requires-authorization` | the issuer sets the RequireAuth flag |
| `-operator <name>` | who is accountable |
| `-reason <text>` | why this issuer's paper may be held |

### reanchor {#reanchor}

Move an EVM live scanner (Ethereum, BSC or a network added from the console) that waits on a block its node no longer keeps (evm_node_state_unavailable or evm_node_history_unavailable), or answers past the client's ceiling (evm_node_response_too_large), to a finalized block, skipping the blocks between. Refused unless the archive endpoint proves that nothing of this deployment moved in them: every tracked address has the same native balance, nonce and token balances at both ends, and no listed token's transfer touches one. Nothing in the skipped blocks is credited. Prefer a node that serves those blocks: the scanner then reads them all.

| Flag | Meaning |
|---|---|
| `-network <uuid>` | network id |
| `-anchor <block>` | a block the network's node has finalized; the newest, so it still keeps the next |
| `-archive <url>` | an archive node of the network, not its configured node: state at any block, eth_getLogs over the gap; left out, from FIATLESS_ARCHIVE_URL or its _FILE, so a key in it stays out of the process list |
| `-log-span <blocks>` | blocks per eth_getLogs call (1000) |
| `-operator <name>` | who is accountable |
| `-reason <text>` | why the gap may be skipped |

### evm-untraceable-pass {#evm-untraceable-pass}

Let an EVM live scanner (Ethereum, BSC or a network added from the console) that waits on a block its node cannot trace (evm_node_trace_failed) read it without the block's trace. Each transaction is traced alone on the configured node; those named in -tx must fail their own trace and are read with no internal transfers, after the archive's replay of each shows what it paid tracked addresses. Refused unless every other transaction traces, and unless -uncredited names what the untraced ones paid this deployment, which is then not credited by the scanner. The scanner reads the block at its next cycle.

| Flag | Meaning |
|---|---|
| `-network <uuid>` | network id |
| `-blocks <n>` | a run: the block and the n-1 after it, each proven the same way (1, at most 16) |
| `-tx <hash,...>` | the transactions whose own trace fails; none when each traces alone |
| `-archive <url>` | an archive node of the network, not its configured node, that answers debug_traceTransaction with prestateTracer; left out, from FIATLESS_ARCHIVE_URL or its _FILE |
| `-uncredited <wei>` | what a refusal named them paying tracked addresses, left uncredited |
| `-operator <name>` | who is accountable |
| `-reason <text>` | why the block may be passed |

### tron-unreadable-check {#tron-unreadable-check}

Check, before you pass it with TRON_CANONICAL_PASS_UNREADABLE, that a transaction the Tron scanner cannot read (tron_contract_unreadable) names no address this deployment tracks. It reads the transaction, its execution and its block's balance trace from a java-tron node's HTTP API, finds every address there, Base58 or hex (topics, ABI data, 41-prefixed values), and prints them. Refused, naming why, when one is tracked or the node lacks an answer: mainnet TronGrid keeps no balance trace. The network's configured node (TRON_NODE_ADDRESS) must record the transaction alike, with the same contract in the same block, or the pass is refused too. Read-only: it records nothing.

| Flag | Meaning |
|---|---|
| `-tx <id>` | the transaction the scanner names |
| `-block <hash>` | the block the scanner names |
| `-node <url>` | a java-tron HTTP API of this network whose storage.balance.history.lookup was true when it processed the block; https on mainnet unless the address is private and the URL has no query; left out, from FIATLESS_TRON_TRACE_NODE_URL or its _FILE |

### solana-unreadable-check {#solana-unreadable-check}

Check, before you pass it with SOLANA_CANONICAL_PASS_UNREADABLE, that a transaction the Solana scanner cannot read (solana_transaction_unreadable) names no address this deployment tracks. It asks the network's configured node (SOLANA_NODE_URL) for the transaction in jsonParsed and for its finalized block, and compares every account key, every token balance's owner and any address anywhere in the answer with the tracked addresses. Refused, naming why, when one is tracked, when an account or owner is no address, or when the block is not the one named. Read-only: it records nothing.

| Flag | Meaning |
|---|---|
| `-network <uuid>` | the checkpoint's network id |
| `-tx <signature>` | the transaction the scanner names |
| `-block <hash>` | the block the scanner names |

### reverse-gap-credit {#reverse-gap-credit}

Reverse an operator's deposit gap credit that a decoder later recorded again, when the ledger counts exactly that credit more than the chain holds at the address (LedgerAboveChain). A credit naming the transaction is reversed by itself as the transaction posts; this is for one that named none, or another. Refused, reversing nothing, unless the alarm is open, its reading settled and unchanged, its amount the credit's, no spend at the address names no wallet, and the asset's ledger account is active.

| Flag | Meaning |
|---|---|
| `-incident <uuid>` | the open ledger_above_chain incident |
| `-credit <uuid>` | the credited deposit gap it counts again |
| `-amount <amount>` | what the alarm counts above the chain |
| `-operator <name>` | who is accountable |
| `-reason <text>` | what was checked, and what it showed |

## Recovery after a point-in-time restore

A restore forgets the payouts sent and the deposit addresses handed out after its point; the chain does not.

### recovery-begin {#recovery-begin}

Declare a restore before the api serves: payouts, sweeps and new deposit addresses wait until recovery-accept. The api opens one by itself when the database's cluster changed; an earlier point than an open recovery reaches back to widens it.

| Flag | Meaning |
|---|---|
| `-recovery-point <time>` | the point restored to, RFC 3339 |
| `-operator <name>` | who is accountable |
| `-reason <text>` | which restore, and why |

### recovery-status {#recovery-status}

Show the open recovery: the treasury transfers the restored database did not know, the payouts it would send again, the deposit index floors, and what keeps it open.

### recovery-match-payout {#recovery-match-payout}

Settle a restored queued payout on the transfer that paid it after the point: it holds, posts and confirms as its lane would have, and is never sent again. Every network; refused unless the transfer pays its asset, amount and destination from the treasury and moved from it exactly that, its fee and any rent (on Bitcoin, spending the treasury's coins alone).

| Flag | Meaning |
|---|---|
| `-withdrawal <uuid>` | the restored queued payout |
| `-tx <hash>` | the transfer that paid it |
| `-operator <name>` | who is accountable |
| `-reason <text>` | what you checked |

### recovery-record-outflow {#recovery-record-outflow}

Record a transfer the restored database did not know that paid no restored payout (a payout requested after the point, a gas top-up, a send by hand) as a treasury incident.

| Flag | Meaning |
|---|---|
| `-network <uuid>` | network id |
| `-tx <hash>` | the transfer |
| `-pays-no-restored-payout` | you checked it paid none of the restored payouts it pays exactly |
| `-operator <name>` | who is accountable |
| `-reason <text>` | what it was |

### recovery-index-floor {#recovery-index-floor}

Hand out the network's next deposit address above this index, and on every network that derives from the same seed and path, so no address issued after the point is issued again.

| Flag | Meaning |
|---|---|
| `-network <uuid>` | network id |
| `-index <n>` | the highest index handed out before the failure: the old database, the logs' "deposit address issued" lines, or your merchants' records |
| `-operator <name>` | who is accountable |
| `-reason <text>` | where the number comes from |

### recovery-accept {#recovery-accept}

Close the recovery once every scanner has read the blocks of the first 5 minutes after it opened (and on Solana 183 blocks, on XRPL 21 ledgers, made after them), every unknown transfer is decided, every network has a floor, and the EVM payout lane has checked the treasury nonce of each EVM network with a payout not yet sent, and sees no treasury transaction pending that has not landed, and each EVM treasury's stated nonce is below one this database signed or a confirmed block shows taken.

| Flag | Meaning |
|---|---|
| `-old-evm-nonce <network id>=<n>` | the highest nonce the network's treasury used on the old instance or an explorer, or none if it never sent; once per EVM network with a treasury |
| `-operator <name>` | who is accountable |
| `-reason <text>` | what you checked |

## The schema, as the schema owner

the deploy's migrate job runs this.

### migrate {#migrate}

Apply each migration the database lacks, then each function, view and trigger definition whose file changed or whose object is gone, and drop a definition no longer shipped. One run at a time: a second waits for the first. A migration that fails stays dirty, and every later run refuses until force records the version the database is at. A schema newer than this binary is left as it is. After the flags: up (the default), down &lt;n> or down -all (proofs and development; production moves forward), force &lt;version>, or version.

| Flag | Meaning |
|---|---|
| `-database <url>` | the schema owner's PostgreSQL URL, with sslmode=verify-full or a unix socket; keep its password in a passfile; left out, from FIATLESS_MIGRATION_DATABASE_URL or its _FILE, so it stays out of the process list |
| `-path <dir>` | a migrations directory to apply in place of the one this binary was built with |
