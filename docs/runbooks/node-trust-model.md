# What Fiatless believes: its nodes

Fiatless reads each network through one node or provider, the one its setting
names (`ETHEREUM_NODE_URL`, `BSC_NODE_URL`, `TRON_NODE_ADDRESS`,
`BITCOIN_NODE_URL`, `XRPL_NODE_URL`, `SOLANA_NODE_URL`, or a console-added
network's profile), and it believes what that node says. It has no second
source to compare with: reading several nodes and checking them against each
other is planned after v1. So the integrity of every credit, every
`transaction.confirmed` event and every payout outcome is the integrity of
your nodes.

Run your own nodes where you can, on a network you control
([node-setup-guide.md](node-setup-guide.md) says what each needs). Where you
cannot, use a reputable provider's paid plan over `https://`. Never point a
mainnet install at a free public endpoint: it is rate-limited, often pruned
and untraced, run by someone you have no agreement with, and its operators
say it is not for production (Solana's public RPC is one).

## What Fiatless takes from the node

- Every block, every transaction in it and the transaction's outcome: its
  status, logs, internal transfers and balance changes. This is what each
  deposit is credited from.
- How deep or final a block is: the head, and on EVM the safe and finalized
  tags when a policy uses them.
- The balances, nonces, sequences and coins that payouts and sweeps are
  planned against, and the treasury's custody readings.
- Fee quotes and dry runs.
- Whether a payout landed.

## What Fiatless checks anyway

These checks need no second source:

- **The network.** At every start each network asks its node which network
  it serves (EVM chain id; Bitcoin, Tron and Solana genesis; XRPL
  `network_id`) and is left out, named in `/readyz`, when the answer is
  another network.
- **Its own decoding.** Fiatless decodes what the node sends with its own
  decoder (Tron's protobufs as java-tron reads them) and credits only the
  assets you listed.
- **Bounded reading.** Answers are read under a size limit on each value and
  a time limit on each read, and one that stops arriving is cut off and read
  again ([lane-backlog-alerts.md](lane-backlog-alerts.md) names each refusal
  and wait).
- **Its own signatures.** Fiatless signs every payout and sweep itself. A node
  cannot change a signed transaction's destination or amount, and an EVM
  signature carries its chain id, so it is valid on one network only.
- **Fee ceilings.** A payout never pays more fee than its ceiling allows,
  whatever the node quotes: each EVM network's fee limits (its console page),
  `TRON_OUTBOUND_FEE_LIMIT_SUN`, `BITCOIN_OUTBOUND_MAX_FEE_RATE`, XRPL's fixed
  `XRPL_OUTBOUND_FEE_DROPS`, and Solana's 5000-lamport base fee.
- **Transport.** On mainnet every node, index and explorer URL must be
  reached over TLS unless it sits at a literal loopback or private IP address
  (a host name, a compose service name included, is not one); a URL with a
  query is never sent over plain `http://`, and `ETHERSCAN_BASE_URL` is
  `https://` alone. A network whose URL breaks the rule is left out, naming
  the setting. No client follows a redirect: a URL that redirects fails every
  call with `refused redirect` rather than reach another server.

## What a lying node can do

A node that is wrong, compromised, or reached through someone who can change
its answers (any hop on a plain `http://` connection) can:

1. **Credit money that never arrived.** It can invent a transaction to a
   customer address, or raise the amount of a real one. Fiatless credits it,
   tells the merchant `transaction.confirmed`, and the custody readings, which
   come from the same node, agree. It shows only when a sweep or payout tries
   to spend coins that are not there and the network refuses it.
2. **Hide money that did arrive.** It can leave a transaction out, so the
   customer is not credited. Deposit reconciliation compares each deposit
   address's balance with what was credited and raises a difference as
   `DepositGapsOpen`, but on every family except Bitcoin, whose balances come
   from the Esplora index, it asks the same node, so a node that lies
   consistently passes it.
3. **Confirm too early.** It can report a depth or a finality the chain never
   reached.
4. **Make payouts cost more or wait.** It can quote fees up to your ceilings,
   refuse to relay a payout, or answer slowly.
5. **Misreport a payout.** It can hide a payout that landed or report one as
   failed, so its amount goes back to the balance and the merchant may request
   it again: the same money paid twice.
6. **Stop a network.** It can answer wrongly, slowly or hugely, so the
   network's scanner waits on one block, named in `/readyz`, and its payouts
   and sweeps wait with it.

What each family takes on the node's word, beyond that list:

| Family | Taken on the node's word |
| --- | --- |
| EVM (Ethereum, BSC, console-added networks) | A transaction's sender, recipient, value, logs and traced internal transfers. They are not yet checked against the block header's transactions and receipts roots, so a provider can turn a real transaction into a credit under a genuine block. Binding them to the header comes with the multi-node check. |
| Tron | Each transaction's result: its logs, internal transactions and fee. Which block is solidified. |
| Bitcoin | The coins each input spends, their values and addresses (Bitcoin Core's `getblock` at verbosity 3). Each block is held to its own proof: its header hashes to the hash the node named and meets the work its bits claim, within a retarget period's bounds, and its transactions' bytes hash to their txids and the header's merkle root, so on mainnet a node cannot invent a block (on signet and the testnets the work is cheap, and testnet3 and testnet4 skip the parent rule). The Esplora index only names which blocks touched an address; their contents come from the node. With `BITCOIN_WALLET_ADDRESS_TYPE` p2tr (the default), p2wpkh or p2sh, every signature commits to the amount it spends (BIP143 for segwit v0, BIP341 for taproot), so a node that understates a coin cannot make Fiatless sign the difference away as fee. A legacy p2pkh signature does not, so p2pkh is refused as the install's own address type; payouts to p2pkh addresses work. |
| XRPL | Which ledgers are validated, and each transaction's metadata: the balance changes deposits are read from. A payout's `LastLedgerSequence` window starts at the node's validated ledger, never below the last ledger the scanner read and never more than 20 past it (the payout waits while the node is further ahead), so a node cannot keep a signed payout alive past what the scanner will read. |
| Solana | Which blocks are finalized, and the balances before and after each transaction that the node renders: SOL and token deposits are read from them. A payout is signed under a blockhash the scanner read, its expiry counted from that block's height (plus 150), and a block's height is taken only as its parent's plus one; a dropped send is proven absent only once the scanner has read 32 blocks above the block past its expiry, so a node cannot shorten a payout's life into a second send. |

## Choosing a provider

- **TLS and its own key.** An `https://` URL, and a key for this install
  alone. A node URL often carries its key in its path or query, so treat it
  as a secret: write it in a file and name the file with `<SETTING>_FILE`
  (for example `ETHEREUM_NODE_URL_FILE`), which keeps it out of
  `docker inspect`.
- **What the network needs.** Traces and receipts on EVM, constant calls and
  internal transactions on Tron, the spans and versions Solana's scanner asks
  for, history as old as your longest outage. The setup guide lists each, with
  the check to run before you switch.
- **Rate.** A plan at least the rate the setup guide gives, times your
  replicas: a provider that refuses with 429 holds the scanner too.
- **Your own resolvers.** A DNS answer you do not control can send every node
  setting elsewhere ([launch checklist](mainnet-launch-checklist.md#resolvers)).
- **Unset is not a choice.** Set every node URL of a network you run. Unset,
  `SOLANA_NODE_URL` falls back to Solana's public endpoint.

See also [SECURITY.md](../../.github/SECURITY.md) for what counts as a
security bug: a node you configured lying is the trust above, not a bug,
while a node answer that crashes the process, grows its memory without bound
or leaks a credential is one.
