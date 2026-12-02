# Node setup guide

What each network's node must do for Fiatless, what it takes to run one
yourself, and the check to run before you point Fiatless at it. Fiatless
believes its nodes ([node-trust-model.md](node-trust-model.md)), so run your
own where you can, on a network you control. Solana and BSC are the
exceptions most operators cannot meet: their nodes need hardware few hosts
have, so take them from a reputable provider's paid plan over `https://`.

The hardware figures are the client projects' own, dated where their pages
date them; chains grow, so check the linked page before you buy. Every start
also checks that each node serves the network its setting names and leaves a
network on the wrong node out, named in `/readyz`.

For every node:

- Reach it over `https://` unless it sits on your private network. On mainnet
  Fiatless leaves out a network whose node, index or explorer URL is plain
  `http://` to anything but a literal loopback or private IP address (a host
  name, a compose service name included, is not one: give a Bitcoin Core node,
  which speaks plain HTTP, as a private IP or put it behind TLS), or plain
  `http://` with a query, and names the setting. No client follows a
  redirect: set the URL the server answers at itself.
- Keep its URL in a file named by `<SETTING>_FILE`: a provider's URL often
  holds its key.
- Give it a rate (`*_RPS`) that its plan allows, divided by your replicas.
- Keep it next to Fiatless: every block is read in full, in order, so latency
  and bandwidth to the node set how fast a network catches up.

## Ethereum

Needs: JSON-RPC with `eth_getBlockReceipts` and a trace method
(`debug_traceBlockByNumber` with `callTracer`, or `trace_block`), and state as
old as the scanner's worst lag. A full node keeps about 128 blocks of state,
about 25 minutes; an archive node has no such bound. The details, and what
happens when a node falls short, are in
[the EVM provisioning runbook, 5A](canonical-evm-runtime-provisioning.md#5a-node-requirements-and-scanner-throughput)
and [the launch checklist, section 1](mainnet-launch-checklist.md#1-nodes).

Run it yourself: an execution client and a consensus client side by side.
Geth's [hardware page](https://geth.ethereum.org/docs/getting-started/hardware-requirements)
asks for 4 cores, 16 GB of RAM, a 2 TB SSD for Geth and its consensus client
together (a snap-synced full node was above 650 GB in September 2022), and
25 Mbit/s or more with no data cap. A Geth 1.16 path-based archive node with
full flat state history needs about 2 TB
([archive mode](https://geth.ethereum.org/docs/fundamentals/archive)).
Enable the trace module: Geth `--http.api eth,net,web3,debug`; Erigon, reth or
Nethermind serve `trace_block` once their `trace` module is on.

Check it: `eth_chainId` answers `0x1`, and the three calls the launch
checklist times for BSC answer for a recent full block in well under a
second each.

## BSC

Needs: as Ethereum, and more of it. A block comes every 0.45 s, so the node
must serve about 25 requests a second to the scanner (`BSC_RPS=25`), answer a
block, its receipts and its trace each well under 0.7 s, and keep state for
the longest outage you accept: about 125 blocks, under a minute, on a full
node. In practice that is an archive node or a provider plan that traces old
blocks.

Run it yourself (BNB Chain's
[node best practices](https://docs.bnbchain.org/bnb-smart-chain/developers/node_operators/node_best_practices/)):
a full node takes 16 cores, 64 GB of RAM and a 3 TB SSD; an archive node, on
BNB Chain's Erigon, 16 cores, 128 GB of RAM and 10 TB of NVMe; at least
5 MB/s of bandwidth for either.

Check it: the timed calls in
[the launch checklist, section 1](mainnet-launch-checklist.md#bsc-bsc_node_url-bsc_rps),
on a block near the gas limit.

## Tron

Needs: java-tron's gRPC (`TRON_NODE_ADDRESS`, `TRON_NODE_TLS=true` off your
own network), its WalletSolidity service, `vm.supportConstant = true`,
`vm.saveInternalTx = true` set before the node processes the blocks you will
scan, and `storage.balance.history.lookup = true` for block-bound TRX custody.
Tron sweeping also needs Tronscan's API for wallet history
(`TRONSCAN_BASE_URL`). Each flag, what it costs when it is missing, and the
TronGrid settings are in
[the launch checklist, section 1](mainnet-launch-checklist.md#tron-tron_node_address-tron_node_tlstrue).

Run it yourself (java-tron's
[deployment page](https://github.com/tronprotocol/documentation-en/blob/master/docs/using_javatron/installing_javatron.md)):
16 cores, 32 GB of RAM, a 3.5 TB or larger SSD and 100 Mbit/s are
recommended (8 cores, 16 GB and 3 TB at the least). Off your own network,
reach its gRPC through a TLS terminator that proxies gRPC, as TronGrid's port
443 does.

Check it: `curl -s -X POST <node-http>/wallet/getnodeinfo | jq
.configNodeInfo.supportConstant` prints `true`, and the node's `config.conf`
sets `vm { saveInternalTx = true }`.

## Bitcoin

Needs: Bitcoin Core 25.0 or later (its `getblock` at verbosity 3 carries the
coins each input spends), with RPC authentication (`BITCOIN_NODE_USER`,
`BITCOIN_NODE_PASSWORD`), unpruned or pruned only below where the scanner
reads, and Core 24's `gettxspendingprevout` for the restore checks. No
`txindex` is needed. History needs an Esplora-compatible index
(`BITCOIN_HISTORY_INDEX_URL`): it names which blocks touched an address, and
the node supplies their contents. No public endpoint serves verbosity 3.

Run it yourself: Bitcoin Core's own figures
([bitcoin.org](https://bitcoin.org/en/full-node)) are over 750 GB of disk
unpruned, about 20 GB a month down after a first download of about 740 GB,
and often 200 GB a month or more up (`-maxuploadtarget` caps it). Blockstream's
[electrs](https://github.com/Blockstream/electrs), the Esplora backend, needs
no `txindex`; its indexes took 610 GB in June 2020, with about twice that free
while it compacts.

Check it: `bitcoin-cli getnetworkinfo` reports `version` 250000 or more, and
`bitcoin-cli getblockchaininfo` reports `"pruned": false` (or a
`pruneheight` below the block you scan from).

## XRPL

Needs: rippled 1.11 or later (its `server_info` names the network), JSON-RPC
over `https://`, validated ledgers back past your longest outage
(`online_delete` keeps that many), `account_tx` for wallet history, and
rippled 2.4's `simulate` for payout dry runs.

Run it yourself (XRPL's
[system requirements](https://xrpl.org/docs/infrastructure/installation/system-requirements)):
8 or more cores at 3 GHz, 64 GB of RAM, an SSD or NVMe disk that sustains
10,000 IOPS (not AWS EBS), and a gigabit interface, for production. Keep
`online_delete` at least a day of ledgers (about 20,000).

Check it: `server_info` answers with your network's `network_id` (0 on
mainnet) and `complete_ledgers` covering the ledgers you need.

## Solana

Needs: JSON-RPC at `finalized` commitment that accepts a `getBlocks` span of
64 slots, `getBlock` with `transactionDetails` `accounts` and
`maxSupportedTransactionVersion` 1, `getSignaturesForAddress`, and history back
to `SOLANA_HISTORY_FLOOR_SLOT`. Set `SOLANA_NODE_URL`: unset it falls back to
Solana's public endpoint, which is rate-limited and not for production.

Run it yourself: Agave's
[requirements](https://docs.anza.xyz/operations/requirements) for an RPC node
are 16 cores (32 threads) at 2.8 GHz or more with SHA extensions and AVX2,
512 GB of RAM for the account indexes, separate NVMe disks for accounts
(1 TB or more), ledger (1 TB or more) and snapshots (500 GB or more), and
1 Gbit/s symmetric. Most operators take a provider's dedicated node instead.

The Fiatless host has a floor too. Solana's largest possible block, the
protocol's 100M compute units filled with the cheapest transactions that each
load 96 token accounts, is about 74,600 transactions and 4.75 GB of JSON in
the rendering Fiatless reads. On an idle 16-core host its read and decoding
alone projected to 43 s (2026-11-17), against the Solana scanner's 45 s run
and the 85 s of its 90 s lease a block's read may take; under load the same
read projected to about 80 s. Moving 4.75 GB takes about 40 s at 1 Gbit/s,
and Fiatless reads it as it arrives. So give the Fiatless host fast cores and
a link of 1 Gbit/s or more to the node, and measure the release you run on
your own host, with nothing else running, before you rely on it:

```sh
cd application/backend
FIATLESS_BUDGET_TESTS=1 FIATLESS_SOLANA_PROTOCOL_MAX=1 go test -v -count=1 \
  -run '^TestABlockAtTheProtocolsMaximumIsReadInsideTheRun$' ./internal/chainsync/solana
```

It prints the projection; a host that reads past the lease leaves the Solana
scanner waiting on such a block. A provider may also refuse an answer that
large.

Check it: put the URL in a file only you can read, then
`SOLANA_NODE_URL_FILE=<that file> scripts/nodes/verify-solana-node.sh - mainnet`
checks the methods, spans and genesis the scanner needs (its header lists each
check and the arguments it takes). It never prints the URL's key, and never puts
the URL on a command line, where the process list and the shell history would
keep it. `SOLANA_NODE_URL` has no default: unset, Solana is left out, named in
`/readyz`.
