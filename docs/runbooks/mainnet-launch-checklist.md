# Mainnet launch checklist

What a mainnet deployment needs beyond
[production-deploy-and-rollback.md](production-deploy-and-rollback.md), for the
capped pilot: Tron (TRX, USDT), Ethereum (ETH, USDT, USDC) and BSC (BNB, USDT,
USDC). Each item says what to set, what checks it, and what happens if it is
missed. The last section lists what only the owner can decide.

Nothing here replaces the human-owned release gates in
`docs/V1-DEFINITION-OF-DONE.md`.

## 1. Nodes

Every node must serve the network its variable names. Composition proves it
(EVM chain id, Tron and Solana genesis) and leaves a network on the wrong node
out, named in `/readyz`. The CLI proves it the same way before it reads a
token.

### Tron (`TRON_NODE_ADDRESS`, `TRON_NODE_TLS=true`)

- **`vm.supportConstant = true`.** Without it java-tron answers no constant
  call, so every payout and sweep fee estimate and every token read fails.
  Startup asks the node (`GetNodeInfo`, `configNodeInfo.supportConstant`):
  mainnet leaves Tron out when the node reports false, naming the flag; a node
  that does not answer `GetNodeInfo` composes, and `/readyz`'s `chains` check
  names the flag unconfirmed. Ask the node yourself before the deploy, over
  its HTTP API: `curl -s -X POST <node-http>/wallet/getnodeinfo | jq
  .configNodeInfo.supportConstant` must print `true` (Nile TronGrid did on
  2026-10-13; mainnet TronGrid was not asked).
- **`vm.saveInternalTx = true`.** Without it the node keeps no internal
  transactions, so TRX a contract sends to a customer address (a DEX router, a
  batch payer, a forwarder) is never credited; deposit reconciliation raises
  each one as `DepositGapsOpen`. No API reports this flag:
  `configNodeInfo` has no field for it, and on a quiet chain internal
  transactions are too rare for their absence to prove anything (measured on
  Nile on 2026-10-13: 3 of 260 transactions in 40 blocks). Confirm it in the
  node's `config.conf` (`vm { saveInternalTx = true }`) before the node
  processes the blocks this deployment will scan: a node or snapshot that
  processed them without it does not have them.
- **`storage.balance.history.lookup = true`** for TRX custody bound to a
  solidified block. Without it custody runs on a fallback and the custody
  task names `tron_trx_custody_fallback` once per start.
- **TLS.** A public mainnet endpoint without `TRON_NODE_TLS=true` is refused
  at startup; `TRON_API_KEY` is sent on every call.
- **`TRON_CANONICAL_CONFIRMATIONS_APPROVED`** restates
  `TRON_CANONICAL_CONFIRMATIONS` (mainnet refuses without it), and
  `TRON_CANONICAL_MAX_REORG_DEPTH` stays at most 64.

### BSC (`BSC_NODE_URL`, `BSC_RPS`)

- **An archive node, or a plan that traces blocks as old as the longest
  outage you accept.** A full node keeps about 125 blocks of state, under a
  minute of BSC; a longer outage leaves the scanner waiting on
  `evm_node_state_unavailable` until the node changes.
- **A trace method,** `trace_block` or `debug_traceBlockByNumber` with
  `callTracer`. On mainnet a node with neither commits no block with
  transactions (`evm_node_no_trace_method`), named in `/readyz`.
- **Rate for 0.45 s blocks.** Catching up at three times the chain needs
  `BSC_RPS` of at least 20; 25 read about 8 blocks a second on BSC testnet.
  The node must allow that rate. When it falls behind the 12-block count, BSC
  payouts wait.

### Ethereum (`ETHEREUM_NODE_URL`, `ETHEREUM_RPS`)

- **A trace method,** as for BSC, and receipts.
- **State at the confirmed block** for nonce proofs and
  `EVM_CANONICAL_TERMINAL_VERIFIER=node_state`: a full node keeps about 25
  minutes, which bounds the outage it survives.

Details, measurements and the recovery steps for each case are in
[canonical-evm-runtime-provisioning.md](canonical-evm-runtime-provisioning.md#5a-node-requirements-and-scanner-throughput).

### Resolvers

Run your own DNS resolvers, or point every node variable at a host you
control. On 2026-10-13 a national DNS blocklist answered
`bsc-testnet-rpc.publicnode.com` with a sinkhole; the identity check left BSC
out, and only `/readyz` said so. Alert on `ReplicaNotReady` so a network left
out pages someone.

## 2. Listing the pilot tokens

TRX is provisioned with Tron's network; ETH and BNB are not. On mainnet the
process writes no EVM runtime identity, native asset or allowlist revision
itself, so Ethereum and BSC are left out, named in `/readyz`, and no token of
theirs can be admitted until an audited operator step writes them.
[canonical-evm-runtime-provisioning.md](canonical-evm-runtime-provisioning.md)
covers the identity, the signer binding and the confirmation policy (sections
2, 2A and 4), not yet the native asset and its allowlist revision. Each token is
listed with `admit-asset`, then `enable-asset`, as
[listing-a-token.md](listing-a-token.md) describes. Mainnet has no console
route for it: run the CLI in the `api` container, which has the node
variables it reads the contract through:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml exec api \
  /app/fiatless admit-asset -chain <blockchain-uuid> -standard <standard> \
  -contract <contract> -decimals <decimals> -coin <coin> \
  -operator <you> -reason "<why>"
```

| Network | Token | Standard | Contract | Decimals | Coin |
| --- | --- | --- | --- | --- | --- |
| Tron | USDT | `tron_trc20` | `TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t` | 6 | `usdt` |
| Ethereum | USDT | `evm_erc20` | `0xdAC17F958D2ee523a2206206994597C13D831ec7` | 6 | `usdt` |
| Ethereum | USDC | `evm_erc20` | `0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48` | 6 | `usdc` |
| BSC | USDT | `evm_erc20` | `0x55d398326f99059fF775485246999027B3197955` | 18 | `usdt` |
| BSC | USDC | `evm_erc20` | `0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d` | 18 | `usdc` |

The command reads the contract's decimals and lists nothing when `-decimals`
differs or the contract cannot be read, so a wrong number cannot become
permanent. The contract address is still yours to verify against the issuer
before you run it: it is the asset's identity forever.

## 3. Keys and secrets

- **No local key.** Never reuse the demo stack's API key
  (`application/deploy/local/compose.yml`, granted `withdrawals:write` by
  `nile.override.yml`). Mint every production key fresh and store only its
  digest in `API_AUTH_KEYS_JSON` (`.env.example` shows how).
  `scripts/release/verify-production-contract.sh` refuses the local key on
  every production surface, an override that would turn the demo stack to
  mainnet, and an image build context that could carry it.
- **`WEBHOOK_SIGNING_KEY`.** Required: a mainnet process refuses to start
  without it, because no webhook would be delivered. Generate it once
  (`openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n'`) and keep it: every
  endpoint's secret derives from it, so changing it breaks every integrator's
  signature check at once.
- **Mnemonics stay empty.** Custody is the external signer (section 6).
- Everything else secret comes from your secret manager, as
  `production.env.reference` lists it.

## 4. Deploy and upgrade

Deploy as [production-deploy-and-rollback.md](production-deploy-and-rollback.md)
describes, and require `/readyz` to answer `ready` with no network named in its
`chains` check before you take traffic.

Upgrading from a release before migration 101 (or rolling back past it), stop
every old `api` replica before a new one starts. In an overlap a reorg can halt
a network's scanner with `reorg_projection_failed`; once one release runs,
clear it as [halted-chain-recovery.md](halted-chain-recovery.md) describes. The
deploy runbook has the details.

## 5. Backups with point-in-time recovery

Dumps alone lose everything since the last dump: the restore drill of
2026-10-13 restored identical data in about a minute, but its recovery point
was the age of its dump. Before the pilot, run the database with WAL archiving
or as a managed database with point-in-time recovery, and keep the dump-based
set as a second line. See [backup-restore-and-pitr.md](backup-restore-and-pitr.md).

## 6. Owner decisions still open

- **Pilot limits per payout and per day.** No limit exists in the code; decide
  the numbers and whether the code must enforce them before the pilot.
- **An API rate limit.** None exists: the API limits no request rate of its
  own. Decide the limits per key and per address and enforce them in front of
  the API, at the TLS terminator or a proxy.
- **A dust minimum for unrequested arrivals.** Every arrival of an active
  asset at an address that did not request it opens an
  `UnrequestedArrivalsOpen` incident until an operator decides it, so Tron
  address-poisoning dust opens one per poisoned address. Decide a per-asset
  minimum below which no incident opens.
- **The signer.** Mainnet keeps every mnemonic empty, and a chain without one
  does not compose, so no network runs until the external signer exists
  (lean-plan step 6) or the owner accepts another custody model for the capped
  pilot.
- **The mainnet payout and sweep refusals.** `TRON_OUTBOUND_ENABLED`,
  `EVM_SWEEP_ENABLED` and `EVM_OUTBOUND_ENABLED` are refused on mainnet, so
  mainnet runs deposit-only. Each refusal names a defect that has since been
  fixed; lifting them is the owner's call.
- **An external security review,** targeted at the money paths, before the
  pilot.
