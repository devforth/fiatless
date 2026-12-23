---
title: "Bitcoin, Solana and XRPL"
external: [online_delete, s1.ripple.com, xrplcluster.com]
---

# Bitcoin, Solana and XRPL

Bitcoin Core and its Esplora index, and the Solana and XRPL nodes: what each must answer, which plans do, what they
cost, and the lines to set. These three networks take deposits, pay out and sweep on mainnet as they do on their test
networks; their payouts and sweeps have not yet been run against mainnet nodes, so start them with small amounts. What
Fiatless believes of a node is under [Nodes](nodes.md#trust-model).

## Bitcoin {#bitcoin}

| Fiatless needs | Why | Without it |
|---|---|---|
| Bitcoin Core 25.0 or later, with RPC authentication (`BITCOIN_NODE_USER`, `BITCOIN_NODE_PASSWORD`) | Its `getblock` at verbosity 3 carries the coins each input spends | Start leaves Bitcoin out, naming the version it found. No public endpoint serves verbosity 3. |
| Not pruned, or pruned only below where the scan resumes | Those coins come from undo data, which pruning removes with the block | Start leaves Bitcoin out, naming the pruned height. |
| An Esplora index of the same network (`BITCOIN_HISTORY_INDEX_URL`) | Core has no address index: the index names which blocks touched an address, whether an address was used before Fiatless created it, and each customer address's balance for deposit reconciliation. The blocks it names are read back through the node. | Empty, Bitcoin is left out, naming the setting, on every network. One that serves another network is refused before it is asked about any address. |

No `txindex` is needed. Core speaks plain HTTP: on mainnet give it as a private IP address or put TLS in front of it
([Transport](nodes.md#transport)).

The install's own addresses, its treasury and customer addresses, are p2tr (`BITCOIN_WALLET_ADDRESS_TYPE`, the
default) or p2wpkh, whose signatures commit to the amounts they spend; p2pkh is refused. Payouts go to p2pkh, p2sh,
p2wpkh, p2wsh and p2tr addresses; other witness versions are refused. Choose before the first start: the type decides
the treasury. A later start whose type derives another treasury than the one bound halts Bitcoin: it credits the
addresses it issued, and issues, pays and sweeps nothing until the old type is set again
([Treasury binding](../security/custody.md#treasury-binding)).

A block comes about every 10 minutes, 144 a day: the scanner reads each with `getblock` at verbosity 3 (a full block
answers in some megabytes), plus a head read each poll. The index is asked once per new customer address and by the
deposit reconciliation; `BITCOIN_HISTORY_INDEX_RPS` (2) caps it. Both loads are small; size the node for bandwidth and
disk.

| Option | What it serves | About a month | Checked by us |
|---|---|---|---|
| Your own Bitcoin Core beside your own Esplora ([electrs](https://github.com/Blockstream/electrs)) | Everything, and no third party sees your addresses | The server: Core needs over 750 GB of disk unpruned, about 20 GB a month down and often 200 GB a month or more up ([bitcoin.org](https://bitcoin.org/en/full-node), `-maxuploadtarget` caps the upload); electrs' indexes took 610 GB in June 2020, with about twice that free while it compacts | Signet |
| A hosted Esplora such as [mempool.space](https://mempool.space/docs/api/rest) | The index only, beside your own Core | Its public API is free and rate-limited: past its limits it answers 429, and repeated abuse is banned; more takes an [enterprise sponsorship](https://mempool.space/enterprise) (read 2026-12-04). It sees every customer address you ask about. | Signet |
| A hosted Bitcoin RPC, such as Chainstack's | Core's RPC, if its nodes run Core 25.0 or later | A call is 1 request unit: Bitcoin's load fits Chainstack's $49 Growth plan many times over (read 2026-12-04, [request units](https://docs.chainstack.com/docs/request-units)) | Not yet |

Check a node: `bitcoin-cli getnetworkinfo` reports a `version` of 250000 or more, and `bitcoin-cli getblockchaininfo`
reports `"pruned": false`, or a `pruneheight` below the block you scan from.

```sh
BITCOIN_NODE_URL=http://10.0.0.6:8332
BITCOIN_NODE_USER=fiatless
BITCOIN_NODE_PASSWORD_FILE=/run/secrets/fiatless_api/bitcoin-node-password
BITCOIN_HISTORY_INDEX_URL=https://<your Esplora>/api
BITCOIN_WALLET_ADDRESS_TYPE=p2tr
```

## Solana {#solana}

Solana support is early: it has known issues and has not yet been tested against a production mainnet node, which
needs a paid plan or a node of your own.

| Fiatless needs | Why | Without it |
|---|---|---|
| `SOLANA_NODE_URL`, on every network | There is no default endpoint | Solana is left out, naming the setting. |
| Reads at `finalized` | The scanner reads finalized blocks only | — |
| `getBlocks` over a 64-slot span | A slot may hold no block; the scanner proves a skipped slot empty by a block the node names later, and 64 slots exceed the longest run of skips | Start leaves Solana out: `refuses getBlocks over 64 slots ... pick a node plan that allows that span or run your own node`. |
| `getBlock` with `transactionDetails` `accounts`, `maxSupportedTransactionVersion` 1, its transaction list and its block height | Deposits are read from the balances before and after each transaction; payouts count a blockhash's age in heights | A node that refuses the version refuses the whole block, and the scanner waits on it. |
| `getSignaturesForAddress`, and a block store from `SOLANA_HISTORY_FLOOR_SLOT` on | The history lane walks an address's signatures ([Solana history](#solana-history)) | That history fails, and those addresses are not swept automatically. |

`SOLANA_RPS` (5.8) paces `getBlock`, and the same again the other calls: just under the 6 a second many plans allow
per method.

The Fiatless host has a floor too. The largest block the protocol allows, about 74,600 transactions and 4.75 GB of
JSON in the form Fiatless reads, was read and decoded on four cores in about 20 seconds (measured in November 2026),
against the 85 seconds a block's read may take. Give the host four free cores and a link of 1 Gbit/s or more to the node: moving 4.75
GB takes about 40 seconds at 1 Gbit/s. A provider may also refuse an answer that large.

Check a node before you buy or switch, with the URL in a file only you can read: the script checks the head at
finalized, the genesis, the 64-slot span, the first available block against your floor, the block version and
`getSignaturesForAddress`, and prints the host only, never the key. A refusal for rate is reported as inconclusive,
since rate says nothing about what a plan serves.

```sh
SOLANA_NODE_URL_FILE=<that file> scripts/nodes/verify-solana-node.sh - mainnet <SOLANA_HISTORY_FLOOR_SLOT>
```

A slot comes every 400 ms. At the head the scanner asks about 216,000 `getBlock` a day, some 6.5 million a month, and
about one `getLatestBlockhash` a second, some 2.6 million a month, before payouts and sweeps.

| Option | What it serves | About a month | Checked by us |
|---|---|---|---|
| Your own Agave RPC node | Everything | The server: 16 cores (32 threads) at 2.8 GHz or more with SHA extensions and AVX2, 512 GB of RAM, separate NVMe disks for accounts (1 TB or more), ledger (1 TB or more) and snapshots (500 GB or more), 1 Gbit/s symmetric ([Agave](https://docs.anza.xyz/operations/requirements)) | Not yet |
| Chainstack, Growth plan or higher | Most calls 1 request unit; `getBlock` and `getBlocks` 2 below the node's first available slot plus 5,000; `getSignaturesForAddress` 2 | $49 for 20 million units: the scanner's 9 million a month fit (read 2026-12-04, [pricing](https://chainstack.com/pricing/), [request units](https://docs.chainstack.com/docs/request-units)). Its per-method caps decide the rate: check them with the script. | Not yet |
| Helius | 1 credit a `getBlock` | Its $49 plan has 10 million credits at 50 requests a second, about what the scanner needs; extra credits cost $5 a million once autoscaling is on (read 2026-11-21, [pricing](https://www.helius.dev/pricing)) | Not yet |
| Alchemy, pay as you go | `getBlock` 40 compute units, `getLatestBlockhash` 20, `getBlocks` 10 | About 310 million units a month, about $155 at $0.50 a million (read 2026-12-04, [pricing](https://www.alchemy.com/pricing), [unit costs](https://www.alchemy.com/docs/reference/compute-unit-costs)) | Not yet |
| QuickNode | Its free trial answers `getBlocks` over 5 slots only, so start leaves Solana out; its docs give paid plans 1,005 (read 2026-11-21) | By plan | Free trial refused |
| Solana's public endpoint | 40 calls per 10 seconds per method, and not for production by its own docs | $0 | Never for mainnet |

```sh
SOLANA_NODE_URL_FILE=/run/secrets/fiatless_api/solana-node-url
SOLANA_RPS=5.8
```

### When the cluster is congested {#solana-congestion}

Solana payouts and sweeps pay the base fee alone, 5,000 lamports a signature, with no priority fee. On a congested
cluster a send can expire without being included, and each expiry spends one of the payout's 10 attempts. After about
15 minutes of that the payout fails as `attempts_exhausted`, nothing paid, and the merchant creates it again; a sweep
is planned again by itself.

### Solana history {#solana-history}

The history lane walks an address's signatures with `getSignaturesForAddress`, and reads the blocks they name through
the same node. A short page there means either that the address has no older history or that the node's index stops,
and no Solana RPC says which: so only an address this install allocated, whose floor it recorded at allocation, can be
certified. An address it did not allocate fails as `history_solana_untrusted_floor` and is never swept automatically:
let the install allocate every customer address.

`SOLANA_HISTORY_FLOOR_SLOT` (0, a full archive, unless set) is the oldest slot the lane must read. A node whose block
store starts above it fails each walk as `history_solana_ledger_floor_incomplete`. Raise the floor to fit a node only
where no customer address needs a slot below it.

## XRPL {#xrpl}

| Fiatless needs | Why | Without it |
|---|---|---|
| rippled 1.11 or later whose `rippled.cfg` sets `[network_id]` (`main` or `testnet`) | `server_info` must name the node's network, which is checked at every start; an absent id would read as mainnet's 0 | Start leaves XRPL out, naming `[network_id]`. |
| JSON-RPC over `https://` | The transport rule | Left out on mainnet. |
| Validated ledgers back past your longest outage | The scanner reads every validated ledger in order | It waits until a node serves them. Keep `online_delete` at a day of ledgers (about 20,000) or more. |
| `account_info`, `account_tx` | Whether a new address was used before; the treasury's history | Those readings wait, and an address not proven fresh is not swept automatically. |
| `simulate` (rippled 2.4 or later) | Each payout is dry-run before it is signed, so one the ledger would fail is failed unsigned | A payout is signed without its dry run, and one the ledger fails still pays its fee. |

A ledger closes every 3 to 5 seconds, about 22,000 a day; the scanner reads each with its transactions, about 50,000
calls a day with head reads. `XRPL_RPS` (10) paces them.

| Option | What it serves | About a month | Checked by us |
|---|---|---|---|
| Your own rippled | Everything | The server: 8 or more cores at 3 GHz, 64 GB of RAM, an SSD or NVMe disk that sustains 10,000 IOPS (not AWS EBS) and a gigabit interface ([XRPL](https://xrpl.org/docs/infrastructure/installation/system-requirements)) | Testnet |
| Chainstack, Growth plan or higher | rippled's JSON-RPC, a call 1 request unit | $49 for 20 million units: XRPL's 1.5 million a month fit (read 2026-12-04, [pricing](https://chainstack.com/pricing/)). Check `server_info` names `network_id` before you rely on it. | Not yet |
| Public servers: `s1.ripple.com`, `xrplcluster.com`; `s.altnet.rippletest.net` on testnet | Their `server_info` named `network_id` 0, and 1 on testnet, with full history (2026-12-04) | $0, run by others with no agreement with you | Testnet; never for mainnet |

Check a node: `server_info` answers with your network's `network_id` (0 on mainnet) and `complete_ledgers` covering the
ledgers you need.

```sh
XRPL_NODE_URL_FILE=/run/secrets/fiatless_api/xrpl-node-url
XRPL_RPS=10
```
