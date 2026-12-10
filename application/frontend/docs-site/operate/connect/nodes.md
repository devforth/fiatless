---
title: "Nodes"
---

# Nodes

Fiatless reads each network through one node, yours or a provider's, and believes what it says. This page says what each
network needs, what a node could lie about, and how to connect one.

## What each network needs {#what-each-network-needs}

A network runs once its wallet seed and its node are set. Tron alone has a default node, TronGrid's public endpoint:
enough for the Nile test network, too small for mainnet.

| Network | Settings | What the node must answer | Page |
|---|---|---|---|
| Ethereum, BSC | `ETHEREUM_NODE_URL`, `BSC_NODE_URL` | Full blocks, receipts, traces, recent state | [EVM nodes](evm-nodes.md) |
| Any other EVM network | `EVM_8453_NODE_URL` for chain 8453 | The same | [EVM nodes](evm-nodes.md#dynamic-networks) |
| Tron | `TRON_NODE_ADDRESS`, `TRON_NODE_TLS`, `TRON_API_KEY` | java-tron's gRPC; Tronscan for the treasury | [Tron](tron.md) |
| Bitcoin | `BITCOIN_NODE_URL`, `BITCOIN_HISTORY_INDEX_URL` | Bitcoin Core 25.0 or later, and an Esplora index | [Bitcoin](bitcoin-solana-xrpl.md#bitcoin) |
| Solana | `SOLANA_NODE_URL` | Finalized blocks, a 64-slot `getBlocks` span | [Solana](bitcoin-solana-xrpl.md#solana) |
| XRPL | `XRPL_NODE_URL` | A rippled that names its network, and `simulate` | [XRPL](bitcoin-solana-xrpl.md#xrpl) |

Nodes are most of what an install costs. As a yardstick, the scanners of all six networks fit Chainstack's Pro plan,
$199 a month (read on 2026-12-04).

## What Fiatless believes {#trust-model}

Fiatless reads no second node to compare with. So run your own nodes where you can, on a network you control. Where you
cannot, use a reputable provider's paid plan over `https://`. Never point a mainnet install at a free public endpoint.

**What it takes from the node:** every block and transaction, how deep a block is, balances and nonces, fee quotes, and
whether a payout landed.

**What it checks anyway:**

- At every start, that the node serves the right network.
- The assets: only those you listed are credited.
- Its own signatures: a node cannot change a signed payout's destination or amount.
- Fees: a payout never pays more than its ceiling, whatever the node quotes.
- The size and time of each answer. No client follows a redirect.

**What a lying node can do:**

1. **Credit money that never arrived.** It invents a payment, or raises the amount of a real one. It shows only when a
   sweep or payout tries to spend coins that are not there.
2. **Hide money that did arrive.** Deposit reconciliation compares balances with credits, but except on Bitcoin it asks
   the same node.
3. **Confirm too early.** It reports a depth the chain never reached.
4. **Misreport a payout.** It reports a payout that landed as failed, so its amount goes back to the balance and the
   merchant may request it again: the same money paid twice. On Tron, Tronscan is asked too before an expired payout is
   signed again.
5. **Make payouts cost more or wait.** It quotes fees up to your ceilings, or does not relay a payout.
6. **Stop a network** by answering wrongly, slowly or hugely. A Tron node read with
   [cheap reads](tron.md#small-plans) can even make the api run out of memory, which stops every network. The way out is
   another node.

### Known limits {#known-limits}

This release does not check these. Your own node on a network you control is the protection.

| Family | Not checked | What a lying node could do |
|---|---|---|
| EVM | Transactions and receipts against the block header; a treasury's balance against a state proof | Turn a real transaction into a credit by rewriting its recipient or value. Make a Count take a balance the treasury does not hold |
| Tron | Transactions against the block header; logs and internal transactions | Add or leave out a transaction, or credit an effect that never happened |
| Bitcoin | A block's proof of work and merkle root; the value of the coins a sender spent | Invent a block, or a payment in a real one |
| Solana | Blocks against the cluster's votes; balance changes | Serve made-up blocks and credits |
| XRPL | Which ledgers are validated; transaction metadata | Credit a balance change that never happened |

## Your own node or a provider {#own-node-or-provider}

| Option | Fits when |
|---|---|
| Your own node | You can run it. Ethereum, Tron, Bitcoin and XRPL nodes fit one server each |
| A provider's paid plan over `https://` | Solana and BSC, whose nodes need large hardware, or any network you cannot run |
| A free public endpoint | A test network only |

Get these in writing from a provider: which methods it answers, how old the state and receipts it keeps are, that
requests past the quota are billed and never refused, and a key for this install alone.

Use one node per network. Never put a load balancer over several providers in front of one network: two node
implementations can number an internal transfer differently, and Fiatless tells payments apart by that number.

### Your own resolvers {#resolvers}

A DNS answer you do not control can send a node setting elsewhere. Run your own resolvers, or name each node by an
address you control.

## Set it up {#set-it-up}

Write each node URL in a file and name the file in the setting's `_FILE` form, since the URL often carries a key
([Secrets](secrets.md#where-they-go)):

```sh
ETHEREUM_NODE_URL_FILE=/run/secrets/fiatless_api/ethereum-node-url
BSC_NODE_URL_FILE=/run/secrets/fiatless_api/bsc-node-url
```

Set each network's requests per second below your plan's limit, divided by your api replicas: `ETHEREUM_RPS`,
`BSC_RPS`, `TRON_RPS`, `SOLANA_RPS`, `XRPL_RPS`. Leave room above it on Solana and XRPL, where several readers each use
the full rate. [Settings](../reference/settings.md) lists the defaults.

After a change, create the api's container again ([Applying a change](../install/configuration.md#apply-a-change)).

## Transport {#transport}

On mainnet every node, index and explorer URL is `https://`. Plain `http://` is accepted only to `localhost` or a literal
loopback or private IP address, never to a host name, a compose service name included. Tron's gRPC to a public host
needs `TRON_NODE_TLS=true`, and `TRON_API_KEY` is refused without TLS on every network. A setting that breaks the rule
leaves its network out.

On a test network plain `http://` to a public host is accepted. Use TLS there anyway.

## What start checks {#start-checks}

At every start each network asks its node which network it serves and whether the plan has what the scanner needs. A
network that fails is left out, and the others run. `/readyz`, read with an `admin:metrics` key, names it and says what
to fix, for example:

```
the Solana node at SOLANA_NODE_URL refuses getBlocks over 64 slots, which the scanner needs to prove a skipped slot empty: pick a node plan that allows that span or run your own node
```

The api tries a network it left out again within five minutes, and restarts itself to run it once the node answers
([A network left out](../install/deploy.md#a-network-left-out)).

An EVM node without a trace method is not left out: its scanner waits at the first block with transactions
([Waiting on the node](evm-nodes.md#waiting-on-the-node)).

## A node reset below the checkpoint {#node-reset}

A test network is sometimes reset: its chain starts again from a new genesis. The scanner then halts, `/readyz` names
the network with `node_head_below_checkpoint`, and [ScannerHalted](../alerts/scanners.md#scannerhalted) fires.

- **The node is still syncing, or on another network.** Fix the node, then clear the halt
  ([Halted scanner](../incidents/halted-scanner.md)).
- **The test network itself was reset.** Back up the database. On the network's page select **Start this network over
  with this seed**, type the network's name and a reason, and confirm. Then create the api's container again. This
  removes the network's customer addresses, payments, payouts, sweeps and ledger, and keeps its tokens, policies and
  address index. Your integration must create new customer addresses there. It needs the `custom:treasury.rebind`
  permission.

A mainnet chain does not reset. There the same halt means a node on another chain: fix the node, never start the network
over.
