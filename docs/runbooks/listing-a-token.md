# Listing a token runbook

Adding a token is two audited operator actions, in this order. On mainnet
neither is reachable from the API: listing an asset decides what this
deployment will accept and pay out, and that is a decision a person makes at
the CLI. Off mainnet the console drives the same two actions through the
routes in [From the console (testnet)](#from-the-console-testnet).

```
admit-asset   →  the runtime can DECODE the token. Nothing may move it.
enable-asset  →  the token becomes usable, per capability.
```

Both record an `audit_events` row naming you and your reason.

## Before you start

You need:

- the **blockchain id** of the network (`SELECT id, name, network FROM blockchains`);
- the token's **contract address** — the base58check address on Tron, the
  0x address on EVM, the mint on Solana (plus its token program id);
- its **decimals**, from the token itself, not from a listing site (the
  command reads them from the contract and refuses any other number);
- the **ledger coin** it settles as, by code (`SELECT code, name FROM coins`);
- a canonical scanner that is running for that chain. Activation records the
  position it was verified at, and a halted or unscanned chain has no honest
  answer to give.

Verify the contract independently first. The address is the asset's identity
forever: `chain_assets` rows are immutable and allowlist revisions cannot be
deleted, only superseded. A wrong address means a superseding revision and a
permanent record of the mistake.

A wrong `-decimals` would scale every amount of the token, so the CLI asks the
token and refuses any other number (step 1). The pilot's tokens, as their
contracts answered `name()`, `symbol()` and `decimals()` on 2026-10-13:

| Network | Token | Contract | Decimals |
|---|---|---|---|
| Tron | Tether USD (USDT) | `TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t` | 6 |
| Ethereum | Tether USD (USDT) | `0xdAC17F958D2ee523a2206206994597C13D831ec7` | 6 |
| Ethereum | USD Coin (USDC) | `0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48` | 6 |
| BSC | Tether USD (USDT) | `0x55d398326f99059fF775485246999027B3197955` | 18 |
| BSC | USD Coin (USDC) | `0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d` | 18 |

To check a row yourself, ask the token: `eth_call` of `0x313ce567` on the
contract (EVM), or TronGrid's `wallet/triggerconstantcontract` with
`function_selector` `decimals()` (Tron). Tether can blacklist an address or
pause its USDT on Tron and Ethereum, and Circle its Ethereum USDC. A payout the
token refuses is named `token_refuses_the_transfer` or
`token_refuses_the_treasury`, and a sweep from a deposit address it refuses
`token_refuses_the_transfer`. While it refuses the treasury's own transfer, as
under a pause or a blacklisted treasury, its sweeps wait, uncharged, and resume
by themselves once it accepts that transfer again (see `lane-backlog-alerts.md`,
**DepositsNotSwept**). The two BSC tokens have neither control today.

BSC USDC is an upgradeable proxy (EIP-1967), so a blacklist or a pause can
arrive with an upgrade. `eth_getStorageAt` of slot
`0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc` on the
contract answers its implementation, `0xba5fe23f8a3a24bed3236f05f2fcf35fd0bf0b5c`
on 2026-10-13; a different address means it was upgraded. Re-check its controls
after any upgrade: `eth_call` of `paused()` (`0x5c975abb`) and of
`isBlacklisted(address)` (`0xfe575a87`, any address) both revert today, and an
answer means the token can now refuse a transfer as Ethereum USDC can, named or
held as above.

## 1. Admit

```sh
fiatless admit-asset \
  -chain <blockchain-uuid> \
  -standard tron_trc20 \
  -contract <address> \
  -decimals 6 \
  -coin USDT \
  -operator <you> \
  -reason "<why this token, and who asked>"
```

Supported standards are `evm_erc20`, `tron_trc20` and `solana_spl` (a Solana
asset also needs `-token-program`). Token-2022 mints are refused by name
rather than admitted under a binding that cannot key them.

Before it publishes anything the command reads the contract's `decimals()`
(a Solana mint's decimals) through the network's own node, from the same
environment the server reads: `ETHEREUM_NODE_URL`, `BSC_NODE_URL`,
`TRON_NODE_ADDRESS` (with `TRON_NODE_TLS` and `TRON_API_KEY`) or
`SOLANA_NODE_URL`. Run it where those are set, such as inside the `api`
container. It first proves the node serves that network, as the server does
at startup. It lists nothing and names the cause when:

- `-decimals` differs from what the contract reports ("decimals do not match
  the token contract"). BSC's USDT and USDC have 18 decimals, Tron's and
  Ethereum's 6: correct the number, never the contract;
- the contract cannot be read ("the token contract could not be read"): no
  node is configured for the network, the node serves another network, no
  token answers at the address, or the node did not answer. Fix the cause and
  run it again.

A dynamic EVM network has no reader at the CLI, so its tokens are listed from
the console off mainnet.

This publishes a new allowlist revision containing every asset already live
plus this one — a manifest is a complete snapshot, not a delta — and creates
the asset in `pending_validation` with deposit, withdraw and sweep all off.
Running it twice is safe: the second run reports the asset was already
admitted and publishes nothing. It never holds up a block the scanner is
committing; instead, while it runs, the scanner starts no new block: the block
in flight finishes, the admission waits up to five seconds for it, and the
scanner carries on at its first tick after the admission ends, at most ten
seconds later on EVM and three on Tron. It takes the network's asset states
before its checkpoint, as activating a customer address does, so the two
queue instead of deadlocking. It waits at most half a second for either: a
payout or sweep that holds the checkpoint and then needs the asset states
makes the admission give way, never the other way round. A lost race (a lock
wait that ran out, a deadlock, or another admission that published after it
began) rolls it back whole and it runs again after a short random pause, up to
three attempts. A busy network is no reason to retry it by hand. Only an
admission that says it gave up after three attempts, or that a scanner holds a
live checkpoint lease (one block read outlasted the five seconds), needs
running again.

The command prints the **chain asset id**. You need it for step 2.

## 2. Enable

Only after you have satisfied yourself the token is what it claims to be.

```sh
fiatless enable-asset \
  -chain <blockchain-uuid> \
  -asset <chain-asset-uuid> \
  -deposit -withdraw \
  -verified-by "<how you verified: explorer, issuer, ticket>" \
  -operator <you> \
  -reason "<why it is safe to activate>"
```

Grant only the capabilities you mean: `-deposit`, `-withdraw`. One left off
can be turned on later with `enable-asset-deposit` or `enable-asset-withdraw`,
since `enable-asset` refuses an active asset. Sweeping is not granted here; see
[Sweeping](#sweeping). The command reads the chain's own ingested position and
records it as the verification point, so the asset always carries the real
chain position it was approved at.

It refuses when the asset was never admitted, when it is already active, when
it is quarantined or rejected (no command returns such an asset to pending:
admitting it again changes nothing), and when the chain is halted or has
ingested nothing.

Admission already decodes the token, so a payment of it to a customer address
that did not request it, made while you were verifying, is recorded and
credited to nobody. Within a minute of enabling, the next deposit
reconciliation cycle raises each such address as an `UnrequestedArrivalsOpen`
incident; decide it with `resolve-arrival` as that alert's section says.

No restart. The running backend's scanner adopts the new revision on its next
tick, usually within seconds. Until then it cannot decode the token, so the API
holds every asset on that network closed: `GET /api/v1/assets` shows deposit
and withdraw off, and `POST /api/v1/withdrawals` and `POST /api/v1/wallets`
answer 422 `asset_unavailable`. A refused request writes nothing, so a retry
with the same `Idempotency-Key` succeeds once the tick has run. Payouts already
queued keep their revision and are paid. If the network stays closed, the
scanner could not load the revision: its live task fails every tick (the log
says "could not adopt", and LaneFailingEveryCycle pages), and a restart pins
the new revision.

## Verifying

```sql
SELECT state, deposit_enabled, withdraw_enabled, sweep_enabled,
       verified_position, verification->>'source'
  FROM chain_asset_states WHERE chain_asset_id = '<id>';

SELECT actor_id, action, occurred_at, metadata->>'reason'
  FROM audit_events WHERE target_id = '<id>' ORDER BY occurred_at;
```

On the running backend, `GET /api/v1/assets?network_id=<blockchain-uuid>` lists
the token with `deposit` and `withdraw` on once the scanner has adopted it.

In the operator console the asset appears in the **Assets** panel of its
network's page (Blockchains → the network), where a pending asset is enabled,
and as a token on its coin's page; its admission and activation appear in
**Audit Events**.

## From the console (testnet)

Off mainnet the backend mounts three operator routes (scope `admin:chains`,
`server/router.go`) that run the same two actions as the CLI, under the same
`audit_events` rows. As at the CLI, **decimals come from the contract**: the
route asks the token itself and refuses a request that disagrees, so nobody
types a number a listing site got wrong. Mainnet does not mount them; use the
CLI above.

The flow is describe → choose the coin → admit → enable. No restart: the
scanner adopts the new revision on its next tick and the route waits for it.

The dialog serves the chains whose token is something the node can be asked
about: **EVM** (`evm_erc20`, every network the process runs, built-in or
dynamic), **Tron** (`tron_trc20`) and **Solana** (`solana_spl`; you type the
mint, the chain supplies the token program). **XRPL** and **Bitcoin** have no
describer and answer 409 `no_describer`: an XRPL issued currency is an
issuer plus a currency code, approved and admitted at the CLI above, and
Bitcoin has no tokens.

1. **Describe.** `GET /api/v1/blockchains/{blockchain_id}/tokens/describe?contract=<address>`
   asks the contract for `decimals()`, `symbol()` and `name()` over the
   running runtime's own node connection and answers with the normalised
   contract, the `chain_asset_id` admission would give it, and whether this
   deployment already lists it (`already_admitted`, `state`). It writes
   nothing. A network no runtime in this process can read answers 409
   `no_describer`; an address with no token behind it answers 409
   `not_a_token`; a node that does not answer is a 503. On Solana the
   describer reads the mint account instead (owner program, decimals) and
   the Metaplex metadata for a name and symbol; a Token-2022 mint is
   described under `solana_token_2022` and refused by name with 409
   `unsupported_standard`, on this route and on admit, before anything is
   written.

2. **Choose the coin.** The ledger coin the token settles as, by code or id
   (`GET /api/v1/coins`). An unknown coin is a 400.

3. **Admit.** `POST /api/v1/blockchains/{blockchain_id}/assets` with
   `{"contract","coin","decimals","reason"}`. The route describes the
   contract again server-side and admits it with the chain's decimals; a
   request whose `decimals` differ is refused with 409 `decimals_mismatch`
   and nothing is published. An asset already in the live manifest answers
   **200** `status: admitted` with `already_admitted: true`. A published
   revision answers **202**, and the `status` says what the running backend
   did with it: `adopted` means the network's scanner reloaded its token map
   and already decodes the token (the route waits up to twelve seconds for
   the scanner's next tick, which is how long a tick can take); `pending_restart`
   means this process did not follow — a runtime without in-process adoption,
   or a reload that failed, which the backend log names as "could not adopt".
   Only then is a restart needed. The `revision` number is in the JSON for
   the audit trail; the sentence the operator reads names the token and the
   network. Adoption refuses while a scanner tick holds its checkpoint lease;
   the scanner starts no new block while the admission runs, and the route
   waits up to five seconds for the block in flight before answering 409
   `scanner_busy`; a halted checkpoint is 409 `checkpoint_halted`.

   How the scanner follows, on every chain: a claim that misses because the
   checkpoint is on a newer revision loads the network's assets again for
   exactly that revision, swaps decoder and revision together, and retries
   the claim (EVM's own runtime reloads the network's snapshot; the
   chain-neutral bundle re-runs its `LoadAssets`). The public API lists assets
   and admits payouts and deposit wallets against the scanner's live revision,
   so an admission closes the network only until that tick, never until a
   restart.

   Payouts already queued or in flight keep the revision they were created
   under and are paid as before: a revision only adds assets, so every lane
   accepts a payout pinned to the adopted revision or an earlier one while its
   asset stays active and withdraw-enabled.

   Sweeps do the same. A sweep session queued, planned or holding its fee
   before the admission keeps its revision and finishes, gas top-up and token
   leg alike, while its asset and the native asset stay active and
   sweep-enabled. No other sweep on the network waits behind it.

   The bounded history lane follows too, on every chain: EVM loads each
   job's assets by that job's own revision, and Tron, Solana and XRPL
   compose the lane inside `LoadAssets`, so the reload rebuilds it against
   the decoder it just loaded. A wallet backfilled after an admission
   therefore decodes the new token's transfers rather than reading them as
   a stranger's — which matters because the wallet is marked 'completed'
   afterwards and nothing re-runs a completed wallet. The guarantee is
   pinned by TestAdoptingARevisionRebuildsTheHistoryLane in
   `internal/chainsync/runtime`. Until that reload, a Tron job frozen at the
   new revision reads nothing: it waits as `history_tron_decoder_behind_revision`,
   spending no attempt, and reads at the scanner's next tick
   (TestAHistoryJobFrozenAtAListingWaitsForTheScannerToAdoptIt). Solana's and
   XRPL's lanes, testnet only, have no such wait yet.

   A customer address still queued when the listing lands activates as
   before: activation accepts a requested asset pinned at an earlier revision
   while the network's current revision still lists it, and refuses one the
   current revision dropped (`requested_asset_revision_changed`). A pin above
   the current revision is refused the same way.

   A deposit wallet created before the admission keeps its requested assets
   pinned at the revision it was created under. Its history is walked at the
   scanner's revision, which still lists them, so its first enrollment and a
   `fiatless history-resume` after a failed walk both enqueue it as before
   (TestAWalletPinnedBeforeATokenAdmissionIsStillWalked in `internal/ops`).
   Only a requested asset ahead of the scanner waits, retryably, as
   `history_allowlist_not_scanner_ready`. One the scanner's revision does not
   list fails the wallet at once as `history_asset_not_in_manifest`; only a
   hand-edited allowlist can do that, and `fiatless history-resume` requeues
   the wallet once a revision lists the asset again.

4. **Enable.** `POST /api/v1/blockchains/{blockchain_id}/assets/{chain_asset_id}/enable`
   with `{"deposit","withdraw","verified_by","reason"}` — at least
   one capability, and `verified_by` says how a person verified the token is
   what it claims to be. It records the chain's own ingested position as the
   verification point, so the chain must be scanning: 409
   `checkpoint_unusable` means the chain has ingested nothing yet or is
   halted; wait for a block or clear the halt.
   An asset that was never admitted is a 404; one already active is 409
   `already_active`; a quarantined or rejected one is 409 `asset_not_pending`
   (admitting it again changes nothing). As from the CLI, what customers were
   paid of it while it was pending is raised as `UnrequestedArrivalsOpen`
   within a minute.

Every refusal answers the API's error envelope: a stable `error.code` and a sentence, `error.message`, saying what to do.

## Sweeping

An enabled asset is not swept until it has a sweep policy, set on the network's
page in the console (Blockchains → the network → Sweeping): the minimum a
deposit wallet must hold, and the amount left behind. On Solana the native
amount left behind is 0 or at least 0.00089088 SOL, the rent-exempt minimum:
the cluster refuses a sweep that leaves a wallet holding less. The native asset's
policy comes first, because it pays the token transfer's fee, and it cannot be
removed while a token policy on the network remains. Quarantine removes an
asset's policy.

Mainnet mounts no sweep route, so set and remove policies there from the CLI,
in the `api` container as for `admit-asset` (a mainnet command reads the
server's environment and does not run without `WEBHOOK_SIGNING_KEY`).
It runs the console door's checks, a reason of 1 to 200 printable characters
included, and records the same `audit_events` row, naming you as `cli:<you>`
and your reason:

```bash
fiatless set-sweep-policy -asset <chain-asset-uuid> -minimum <amount> -retain 0 \
  -operator <you> -reason "<why this asset is swept>"
fiatless remove-sweep-policy -asset <chain-asset-uuid> -operator <you> -reason "<why it stops>"
```

A new or changed policy takes effect when the backend restarts; removing one
stops sweeping at the lane's next tick. A sweep that already holds its fee when
a changed policy takes effect finishes with the amounts it was planned with;
wallets the old policy had not reserved yet are planned again under the new
one. A changed policy reads every wallet of the asset again: an empty wallet
costs one node round trip and about 25 ms of database time, within a quarter of
each 10 s reserve tick on each replica, so 100,000 wallets take about 8 hours on
one replica at a 50 ms round trip. A wallet that is paid meanwhile is planned
within the hour in a following session and reserved ahead of that backlog (see
`lane-backlog-alerts.md`, **DepositsNotSwept**, item 14). The network's lane must be on
(`EVM_SWEEP_ENABLED`, `TRON_SWEEP_ENABLED`, `SOLANA_SWEEP_ENABLED`,
`XRPL_SWEEP_ENABLED`). Bitcoin sweeps by its own configuration and takes no
policy.

## Turning a token off

There is no `disable-asset` yet. Closing an asset is a quarantine decision with
its own consequences for in-flight withdrawals, and it is not yet implemented —
if you need it now, an operator with schema-owner access must set
`chain_asset_states.state` and clear the capability flags by hand, and should
record why in `audit_events` in the same transaction.
