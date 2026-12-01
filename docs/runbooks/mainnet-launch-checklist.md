# Mainnet launch checklist

What a mainnet deployment needs beyond
[production-deploy-and-rollback.md](production-deploy-and-rollback.md), for
the networks this release pays out on: Tron (TRX, USDT), Ethereum (ETH, USDT,
USDC) and BSC (BNB, USDT, USDC), each with deposits, payouts and sweeping.
This release refuses Bitcoin, XRPL and Solana payouts and sweeping on mainnet
(section 10); this checklist leaves their settings unset.

On a fresh database, sections 1 to 7 in order bring the three networks up.
Each item says what to set, what checks it, and what happens if it is missed.
The last section lists what this release leaves to you.

Nothing here replaces your own release gates, each recorded with its
date, environment, operator, reviewer and result:

- funded deposit, confirmation, payout, sweep and reorg cycles for every
  network and asset;
- soak, provider failover, restart and load tests;
- seed custody: backup, rotation, recovery, access control and a compromise
  runbook;
- protected CI, reviewed release artifacts, and retained SBOMs, image digests,
  signatures and provenance;
- encrypted backups with PITR and a measured restore drill against the stated
  RPO and RTO;
- an independent security review, its findings closed or accepted;
- a capped mainnet canary, a rehearsed rollback and two-person approval.

## 1. Nodes

Every node must serve the network its variable names. Composition proves it
(EVM chain id, Tron and Solana genesis) and leaves a network on the wrong node
out, named in `/readyz`. The CLI proves it the same way before it reads a
token.

Fiatless believes what its nodes say, so a node decides what is credited and
paid ([node-trust-model.md](node-trust-model.md)). Run your own where you can,
or a reputable provider's paid plan over TLS, never a free public endpoint;
[node-setup-guide.md](node-setup-guide.md) says what each family's node needs
and how to check it.

### Tron (`TRON_NODE_ADDRESS`, `TRON_NODE_TLS=true`)

- **`vm.supportConstant = true`.** Without it java-tron answers no constant
  call, so every payout and sweep fee estimate and every token read fails.
  Startup asks the node (`GetNodeInfo`, `configNodeInfo.supportConstant`):
  mainnet leaves Tron out when the node reports false, naming the flag; a node
  that does not answer `GetNodeInfo` composes, and `/readyz`'s `chains` check
  names the flag unconfirmed. Ask the node yourself before the deploy, over
  its HTTP API: `curl -s -X POST <node-http>/wallet/getnodeinfo | jq
  .configNodeInfo.supportConstant` must print `true` (Nile TronGrid and
  mainnet TronGrid, `api.trongrid.io`, both did on 2026-10-13).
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
  at startup; `TRON_API_KEY` is sent on every call. TronGrid serves mainnet
  gRPC over TLS on `grpc.trongrid.io:443`, the Wallet and WalletSolidity
  services together (checked 2026-11-03): set `TRON_NODE_ADDRESS` to it and
  leave `TRON_SOLIDITY_NODE_ADDRESS` empty, which under TLS reads the node's
  own address. Its ports 50051 and 50052 are plaintext. Keyless, TronGrid
  allows 3 requests a second.
- **The key's header.** The key goes out in `TRON_API_KEY_HEADER`, TronGrid's
  `TRON-PRO-API-KEY` unless set; a provider that reads another header (for
  example `x-token`) needs it set. A name a gRPC call cannot carry leaves Tron
  out at startup, naming the setting. Under TLS, set
  `TRON_SOLIDITY_NODE_ADDRESS` if your provider serves WalletSolidity anywhere
  but the node's own address.
- **`TRON_CANONICAL_MAX_REORG_DEPTH`** stays at most 64. Tron's confirmation
  depth is approved in section 3.

### BSC (`BSC_NODE_URL`, `BSC_RPS`)

- **An archive node, or a plan that traces blocks as old as the longest
  outage you accept.** A full node keeps about 125 blocks of state, under a
  minute of BSC; a longer outage leaves the scanner waiting on
  `evm_node_state_unavailable` until the node changes, and one past the
  node's receipt retention on `evm_node_history_unavailable`.
- **A trace method,** `trace_block` or `debug_traceBlockByNumber` with
  `callTracer`. On mainnet a node with neither commits no block with
  transactions (`evm_node_no_trace_method`), named in `/readyz`.
- **Rate for 0.45 s blocks.** Catching up at three times the chain needs
  `BSC_RPS` of at least 20; 25 read about 8 blocks a second on BSC testnet.
  The node must allow that rate. When it falls behind the 12-block count, BSC
  payouts wait.
- **Latency for a full block.** The scanner reads a block, its receipts and
  its trace one after another, and each live run has 8 s for its first block,
  so the node must read a full block (the gas limit was 70M on 2026-10-27,
  when a day's heaviest block used 68M) well inside 8 s. From the host that
  runs Fiatless, time the three calls on a recent block near the gas limit:
  each must answer well under 0.7 s, with a body of many kilobytes, not an
  error. Swap the last body for
  `{"jsonrpc":"2.0","id":1,"method":"trace_block","params":["'$n'"]}` on a
  node that traces with `trace_block`.

  ```sh
  n=0x<block number in hex>; url=<BSC_NODE_URL>
  for body in \
    '{"jsonrpc":"2.0","id":1,"method":"eth_getBlockByNumber","params":["'$n'",true]}' \
    '{"jsonrpc":"2.0","id":1,"method":"eth_getBlockReceipts","params":["'$n'"]}' \
    '{"jsonrpc":"2.0","id":1,"method":"debug_traceBlockByNumber","params":["'$n'",{"tracer":"callTracer"}]}'
  do
    curl -s -o /dev/null -w '%{time_total} s, %{size_download} bytes\n' \
      -H 'Content-Type: application/json' -d "$body" "$url"
  done
  ```

  A slower node falls behind the 12-block count, so BSC payouts wait. One
  that cannot read a block inside the 8 s stops the BSC scanner on that
  block: each run fails, `task_health.last_error` begins `no block finished
  inside the live scanner's 8s run` and asks for each call well under
  700ms, `/readyz` names BSC under `money_lanes` as
  `evm_node_slower_than_run` with that budget and latency, and its `tasks`
  check goes degraded until the node answers faster. When the call still
  running at the cut is the trace, the wait is named `evm_node_trace_failed`
  instead: time the trace of another block with transactions, as above, to tell
  a slow node from a block no node traces ("A block its node cannot trace" in
  the provisioning runbook).
- **TLS.** On mainnet `BSC_NODE_URL` is `https://`: plain `http://` is accepted
  only to `localhost` or a literal loopback or private IP address, so not to a
  host name such as a compose service name, and anything else leaves BSC out,
  naming the setting.

### Ethereum (`ETHEREUM_NODE_URL`, `ETHEREUM_RPS`)

- **A trace method,** as for BSC, and receipts.
- **TLS,** as for BSC: `ETHEREUM_NODE_URL` is `https://`.
- **State at the confirmed block.** Sweeps read balances at the block the
  confirmation policy calls confirmed, and so does a payout proving a treasury
  nonce; the node-state history proof reads at the scanner's newest block. A
  full node keeps about 128 blocks, 25 minutes, of state. At the
  64-block depth of section 3 the confirmed block is already 13 minutes old, so
  a full node survives a scanner outage of about 12 minutes; an archive node
  has no such bound.

Details, measurements and the recovery steps for each case are in
[canonical-evm-runtime-provisioning.md](canonical-evm-runtime-provisioning.md#5a-node-requirements-and-scanner-throughput).

### Resolvers

Run your own DNS resolvers, or point every node variable at a host you
control. On 2026-10-13 a national DNS blocklist answered
`bsc-testnet-rpc.publicnode.com` with a sinkhole; the identity check left BSC
out, and only `/readyz` said so. Alert on `ReplicaNotReady` so a network left
out pages someone.

## 2. Seeds and keys

### Seeds

- **One seed per network.** `TRON_WALLET_MNEMONIC`,
  `ETHEREUM_WALLET_MNEMONIC` and `BSC_WALLET_MNEMONIC`, each with its optional
  `*_WALLET_PASSPHRASE`, reach the `api` from your secret manager, rendered
  into its environment file (`FIATLESS_API_ENV_FILE`), never into a tracked
  file. The process holds them: anyone with access to its host or its
  environment can take every deposit and treasury balance on those networks.
- **Generate each seed fresh and offline,** for this deployment alone. Never
  reuse a test, development or test-stack seed, or one that was ever typed into
  a networked machine. Store it as its lower-case words separated by single
  spaces, with nothing around them, and write any passphrase in printable
  ASCII without a single quote, rendered single-quoted as Keys below says.
  Mainnet refuses a seed in any other spelling, any published test
  phrase whatever its passphrase, and a passphrase that is not in Unicode NFKD
  form, has anything around it, holds a character that is not a letter, mark,
  digit, punctuation, symbol or ASCII space, or holds one of the blanks the
  rule names (`U+034F`, `U+115F`, `U+1160`, `U+17B4`, `U+17B5`, `U+3164`,
  `U+FFA0`, `U+2800`, the variation selectors), and leaves that network out
  with `/readyz` naming the setting. The rule cannot see every invisible
  character, nor two spaces in a row: hence ASCII. A dynamic EVM network (not
  part of this checklist) names its seed in a variable ending in `_MNEMONIC` and
  its passphrase in one ending in `_PASSPHRASE`, or every dynamic network is
  left out.
- **One warning per seed.** At every start the `api` logs one `WARN` per
  network whose seed it holds ("this process holds the network's wallet seed
  phrase"), naming the network and the setting, and the console shows a
  **Seeds on server** pill beside its mode badge. That is the custody this
  release runs on, not a fault.
- **Each treasury is its seed's first address,** index 0:
  `m/44'/195'/0'/0/0` on Tron, `m/44'/60'/0'/0/0` on Ethereum and BSC.
  The first start binds it (section 4), and payouts draw on it.
- **This release has no external signer.** MPC, an HSM or a signing service
  is not supported yet (section 10). Keep the host and its secrets to the
  people who may move these funds.

### Keys

- **No local key.** Never reuse the demo stack's API key
  (`application/deploy/local/compose.yml`, granted `payouts:write` by
  `nile.override.yml`). Mint every production key fresh and store only its
  digest in `API_AUTH_KEYS_JSON` (`.env.example` shows how).
  `scripts/release/verify-production-contract.sh` refuses the local key on
  every production surface, an override that would turn the demo stack to
  mainnet, and an image build context that could carry it.
- **`WEBHOOK_SIGNING_KEY`.** Required: the api and every command refuse to
  start without it on any network, because no webhook would be delivered.
  Generate it once (`openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n'`)
  and keep it: every endpoint's secret derives from it, so changing it breaks
  every integrator's signature check at once.
- Everything else secret comes from your secret manager, as
  `production.env.reference` lists it.
- **Or keep a secret in a file.** Write it into the service's secrets
  directory and set `NAME_FILE` to its path, such as
  `TRON_WALLET_MNEMONIC_FILE=/run/secrets/fiatless_api/tron-seed`:
  `docker inspect` then shows the path, not the value, and no quoting rule
  below applies to it.
- **Render every secret single-quoted.** Compose reads the `api`'s and the
  `admin`'s environment files as env_files: it expands `$` in a value written
  bare or in double quotes (a `$name` it cannot resolve becomes empty, with
  only a warning) and cuts a bare value at ` #`. A secret holding either
  reaches the process changed, and nothing names the cause: a changed
  passphrase derives another treasury, which a first start binds and a later
  start halts its network on (section 4); a changed `DATABASE_PASSWORD` fails
  PostgreSQL's sign-in; a changed `ADMINFORTH_BOOTSTRAP_PASSWORD` fails the
  first console sign-in. Write each secret as `KEY='value'`, which compose
  passes as written. A value holding a single quote cannot be written so
  (compose refuses the file), so keep `'` out of a passphrase. Compose's
  refusal prints the value from the stray quote on: treat that output as the
  secret, and rotate the secret if it reached a shared log. Or generate
  every secret from `[A-Za-z0-9._-]` alone. The deployment inputs file you
  pass with `--env-file` is read the same way, but keep its
  `FIATLESS_MIGRATION_DATABASE_URL` unquoted, with a password from
  `[A-Za-z0-9._-]`: the deploy runbook's force step reads that line with
  `sed`, which would keep the quotes.

## 3. Confirmation depths and money lanes

Add these to the `api`'s environment, with the seeds:

```sh
TRON_CANONICAL_CONFIRMATIONS_APPROVED=25
ETHEREUM_CANONICAL_CONFIRMATIONS_APPROVED=64
BSC_CANONICAL_CONFIRMATIONS_APPROVED=12
BSC_RPS=25
TRON_OUTBOUND_ENABLED=true
TRON_SWEEP_ENABLED=true
EVM_OUTBOUND_ENABLED=true
EVM_SWEEP_ENABLED=true
```

`BSC_RPS=25` is the node rate section 1 asks for BSC. Unset, it is 10: the
scanner then reads about 3 blocks a second against the chain's 2.2, so it
catches up from an outage slowly, and BSC payouts wait meanwhile.

Each approval is its network's confirmation depth, written by value in plain
decimal digits. At the network's first start (section 4) the process seeds its
runtime identity, its native coin (TRX, ETH, BNB), allowlist revision 1 and its
confirmation policy at that count. The approval is read again at every start,
not only the first: a network whose approval is missing, below its floor, above
its ceiling, or written any other way (`012`, `0x40`, `+64`) is left out, and
`/readyz` names the setting. The ceiling is 1000 on Ethereum and BSC, the most
the console accepts for a count, and 10000 on Tron, the most its runtime
accepts; past either a number is a typo.

| Network | Floor | Why | Approved here |
| --- | --- | --- | --- |
| Tron | 19 | Tron solidifies a block after about 19 confirmations; the approval must also equal `TRON_CANONICAL_CONFIRMATIONS` (25 unless set) | 25 |
| Ethereum | 64 | Ethereum finalizes a block about two epochs (64 slots) after it | 64, about 13 minutes |
| BSC | 3 | fast finality: a block is final once its child is justified, which the grandchild's votes prove | 12, about 5 seconds, the count testnet re-acceptance ran |

The policy is written once and cannot be changed in place: a later approval
changes nothing, because the stored policy governs. That holds after a rotation
too: an approval that is missing, out of range or misspelled still leaves the
network out. Only
a valid approval that differs from a stored count is merely warned: the start
logs one `WARN` naming the network, the setting and both counts, and refuses
nothing. On Tron that is `TRON_CANONICAL_CONFIRMATIONS` with its approval. Set
the approval back to the stored count, or make the new depth a reviewed
rotation of the policy head: stop the `api`, run the statements in
[canonical-evm-runtime-provisioning.md](canonical-evm-runtime-provisioning.md)
section 4, "Rotate an existing policy head" (on Tron a `count` policy), then
restate the approval at the new count and start it again.

The four switches run payouts and sweeping on mainnet as on testnet. EVM
payouts and sweeps spend within each network's fee limits: Ethereum starts at
200,000 gas, 50 gwei and 0.005 ETH a payout, BSC at 200,000 gas, 5 gwei and
0.001 BNB, written at its first start. Review them on each network's page
(Fee limits) and change them there; a change applies at the next start. Tron
sweeping needs Tron's wallet
history, which the process reads from Tronscan: set `TRONSCAN_BASE_URL` to
`https://apilist.tronscanapi.com`, Tronscan's own API, written with no trailing
slash and no `/api` (the process trims either), or to your own
Tronscan-compatible endpoint, and `TRONSCAN_API_KEY` to your Tronscan API key.
On mainnet `TRONSCAN_BASE_URL` must be `https://`, or plain `http://` with no
query to a literal loopback or private address; anything else leaves Tron out,
naming the setting, since the key rides on every request. While Tronscan fails, Tron
deposits are credited but not swept and `/readyz` stays `ready`: an outage
clears by itself, so it fails no task cycle. The `api` logs each failed read
as a `WARN` line, `history backfill retry scheduled, spending no attempt`,
with the code `history_tron_provider_unavailable`, naming `TRONSCAN_BASE_URL`,
its host and the HTTP status Tronscan answered, if it answered, and the
wallet's history job keeps that text as its `last_error`. A failed read spends
none of the wallet's history attempts, so no outage, 429 burst or expired key
fails a wallet for good: each waiting wallet reads again at most five minutes
apart and is swept once Tronscan answers, with no other step. A Tronscan that
answers 404 or 400 is the exception, since `TRONSCAN_BASE_URL` then names no
Tronscan API and no wait mends it: each such read is
`history_tron_tronscan_misconfigured`, spends an attempt and fails its cycle as
an `ERROR` line, and after its ten attempts, about 20
minutes, the wallet's history fails, naming the setting, the status and the
path. A restart or deploy during a read spends no attempt either. At startup
the `api` asks the Tronscan at `TRONSCAN_BASE_URL` for its genesis block: one
serving another network (Nile's on mainnet) leaves Tron history out, since its
walks would complete against the wrong chain, and `/readyz`'s `chains` check
names it; with sweeping on, Tron is left out with it. Any other answer is
waited out by the history jobs, by name. The `api` reads `TRONSCAN_API_KEY`
and `TRONSCAN_BASE_URL` only when it starts, so correct a wrong key or URL and
recreate the `api` with `docker
compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api` (a
`restart` or a plain `up -d` can keep the old value), then run `fiatless history-resume` for
each wallet `fiatless history` lists as failed. `fiatless history` counts the
waiting wallets under `RETRYING`.
Payouts draw on each treasury alone: until sweeps have moved deposits there
(section 6), fund it yourself, including the native coin that pays the fees.

No process starts, on any network, while any setting still holds
`production.env.reference`'s `REPLACE-WITH-OPERATOR` placeholder; the refusal
names each one. Replace every placeholder this checklist uses
(`DATABASE_HOST`, `ETHEREUM_NODE_URL`, `BSC_NODE_URL`, `TRON_NODE_ADDRESS`,
`TRONSCAN_BASE_URL`) and empty the rest: `BITCOIN_NODE_URL`,
`BITCOIN_HISTORY_INDEX_URL`, `SOLANA_NODE_URL` and `XRPL_NODE_URL`, whose
networks this checklist leaves unset.
Node, index and explorer URLs are `https://`: mainnet leaves out a network whose
node, index or
explorer URL is plain `http://` to anything but a literal loopback or private
address (a host name, a compose service name included, is not one), or plain
`http://` with a query, naming the setting. No client follows a redirect, so
set the URL the server answers at
itself: one that redirects fails each call with `refused redirect`.

## 4. Deploy and check each treasury

1. **Deploy** as [production-deploy-and-rollback.md](production-deploy-and-rollback.md)
   describes. On a fresh database this first start writes the network catalog,
   binds each network's treasury, the index-0 address its seed and passphrase
   derive, and composes Tron, Ethereum and BSC with what section 3 lists. A
   binding is immutable and says where that network's funds live from then
   on, so check each one before anything is sent to it.
2. **Check each treasury before you fund it.** On an offline machine, derive
   each seed's index-0 address (section 2) with two independent tools and
   compare them character by character. Then, with two people present, run
   this once per network in the `api` container, which holds the seeds,
   replacing `<blockchain_id>` from the table below, `<treasury_address>`,
   `<you>` and `<why>`:

   ```sh
   docker compose --env-file /path/to/operator.env -f compose.yml exec api \
     /app/fiatless bind-treasury -chain <blockchain_id> -address <treasury_address> \
     -operator <you> -reason "<why>"
   ```

   | Network | `<blockchain_id>` | Path your tools derive |
   | --- | --- | --- |
   | Tron | `2f3e352d-6f53-481d-80d4-409d2dcbf4f9` | `m/44'/195'/0'/0/0` |
   | Ethereum | `e80dd2cc-94aa-44c3-9af4-7aaee64d1ab6` | `m/44'/60'/0'/0/0` |
   | BSC | `b8aec6f2-efb1-4e4c-8657-4bc81b4f79e7` | `m/44'/60'/0'/0/0` |

   Enter the address as both tools print it: on Ethereum and BSC in its
   EIP-55 mixed case, on Tron in Base58. The command derives index 0 from the
   seed and passphrase the `api` holds, as the `api` does. It prints `already
   bound to <treasury_address>; nothing changed` when the first start bound
   the address your tools derived: that treasury may be funded. It changes
   nothing, and says why, when:

   - the address fails its checksum (EIP-55 on Ethereum and BSC, Base58Check
     on Tron): a typo, so copy it again;
   - the seed derives another address. The refusal names both: if both tools
     print the one you entered, the `api` holds another seed or passphrase
     than the one you reviewed, and the first start bound a treasury that is
     not your backup's. Send nothing to it: correct the secret, recreate the
     launch database and deploy again;
   - the seed is not spelled as section 2 says, or is a published test
     phrase, naming its setting.

   On a network no start has bound yet, the same command binds the address
   itself, with its signer profile, coin type and path, recording you and
   your reason on the row and in `audit_events` (`chain_signer_binding.bind`):
   a scripted install binds so before the start that would. It covers every
   network, those added from the console included. The row is immutable: no
   command or statement edits or deletes it.
3. **A later start on another seed halts that network.** At every later
   start, a seed or passphrase that derives another treasury than the bound
   one halts that network alone: it keeps crediting the deposit addresses it
   handed out, and issues no new one, pays nothing and sweeps nothing, while
   every other network runs. `/readyz` stays `ready`; its `money_lanes` check
   names the network, the bound treasury and the one the seed derives, and
   the log names the two settings it read and each field that differs,
   stored against derived. Restore the seed and passphrase that derive the
   bound treasury and recreate the `api` (a `restart` or a plain `up -d` can
   keep the old value):

   ```sh
   docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api
   ```

   A seed that is not a valid phrase (a misspelled or missing word), or not
   spelled as section 2 says, is refused before anything is derived, naming
   its setting, and leaves its network out: restore the reviewed seed and
   recreate the `api` with `up -d --force-recreate api`. Neither shows a
   word of the seed. A stored address that fails its own checksum, typed by
   hand, halts its network as mistyped, because no seed derives it: before
   the deployment takes any deposit, recreate the launch database and let
   the start or the command bind it; never edit the row
   ([signer-binding-provisioning.md](signer-binding-provisioning.md)).

   `/readyz`'s `chains` check names any network left out, with why: an
   approval missing, misspelled or out of range; a seed that is no valid
   phrase; a node on another network or out of reach, each named by its
   setting (`the node at BSC_NODE_URL failed its chain id check: EVM RPC chain
   ID 1 differs from configured 56`, `the node at TRON_NODE_ADDRESS is on
   another network`, `the node at TRON_NODE_ADDRESS (TLS per TRON_NODE_TLS)
   could not be read`). Fix each and recreate the `api` with `up -d
   --force-recreate api`; left alone, the process composes it again within
   five minutes and restarts itself. What to keep as evidence of each
   network's activation is listed in
   [canonical-evm-runtime-provisioning.md](canonical-evm-runtime-provisioning.md),
   section 8 and Evidence to retain.

## 5. Listing the tokens

TRX, ETH and BNB came with their networks in section 4. List each token with
`admit-asset`, then `enable-asset`, as [listing-a-token.md](listing-a-token.md)
describes. Mainnet has no console route for either: run the CLI in the `api`
container, which has the node variables it reads the contract through:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml exec api \
  /app/fiatless admit-asset -chain <blockchain_id> -standard <standard> \
  -contract <contract> -decimals <decimals> -coin <coin> \
  -operator <you> -reason "<why>"
```

| Network | `<blockchain_id>` | Token | Standard | Contract | Decimals | Coin |
| --- | --- | --- | --- | --- | --- | --- |
| Tron | `2f3e352d-6f53-481d-80d4-409d2dcbf4f9` | USDT | `tron_trc20` | `TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t` | 6 | `usdt` |
| Ethereum | `e80dd2cc-94aa-44c3-9af4-7aaee64d1ab6` | USDT | `evm_erc20` | `0xdAC17F958D2ee523a2206206994597C13D831ec7` | 6 | `usdt` |
| Ethereum | `e80dd2cc-94aa-44c3-9af4-7aaee64d1ab6` | USDC | `evm_erc20` | `0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48` | 6 | `usdc` |
| BSC | `b8aec6f2-efb1-4e4c-8657-4bc81b4f79e7` | USDT | `evm_erc20` | `0x55d398326f99059fF775485246999027B3197955` | 18 | `usdt` |
| BSC | `b8aec6f2-efb1-4e4c-8657-4bc81b4f79e7` | USDC | `evm_erc20` | `0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d` | 18 | `usdc` |

The command reads the contract's decimals and lists nothing when `-decimals`
differs or the contract cannot be read, so a wrong number cannot become
permanent. The contract address is still yours to verify against the issuer
before you run it: it is the asset's identity forever. It prints the token's
chain asset id. Once you have verified the token, enable it:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml exec api \
  /app/fiatless enable-asset -chain <blockchain_id> -asset <chain_asset_id> \
  -deposit -withdraw -verified-by "<how you verified it>" \
  -operator <you> -reason "<why>"
```

No restart: the running scanner adopts each admission on its next tick.
`admit-asset` prints this line with the network and asset filled in.
`enable-asset` refuses an asset that is already active, naming the
capabilities it has: turn on one it lacks with `enable-asset-deposit` or
`enable-asset-withdraw` `-asset <chain_asset_id> -operator <you> -reason
"<why>"`, which records you and your reason in `audit_events`. Until then a
merchant's payout of it answers 422 `asset_unavailable`, "withdrawals of
this asset are off".

## 6. Sweep policies

An asset is swept into its treasury only once it has a sweep policy. Until a
sweep lane (Tron's, or Ethereum and BSC's) has its first, each start logs a
`WARN` that nothing will be consolidated, naming the command below. Set each
native coin's first, since it pays the token transfers' fees, then each
token's, with the minimum a deposit address must hold before it is swept, and
recreate the `api`, because the sweep lanes read policies when they start:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml exec api \
  /app/fiatless set-sweep-policy -asset <chain_asset_id> -minimum <minimum> -retain 0 \
  -operator <you> -reason "<why this asset is swept>"
docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api
```

`-minimum` and `-retain` are decimals in whole units of the asset, not in its
smallest unit: `-minimum 0.05` on ETH is 0.05 ETH, and `-minimum 10` on USDT
is 10 USDT. A value with more decimal places than the asset has is refused.

| Network | Native coin | `<chain_asset_id>` |
| --- | --- | --- |
| Tron | TRX | `d68c7126-a0e8-5b32-9904-1fb93ea78966` |
| Ethereum | ETH | `0c6a4284-eddd-5649-bf08-cd0965838763` |
| BSC | BNB | `642a2166-d46c-5c78-80da-4d3f77463821` |

A token's chain asset id is the one `admit-asset` printed. A deposit address
is swept once its history is certified: on Ethereum and BSC by `node_state`
from the network's own node, on Tron by its history lane. The rules are in
[listing-a-token.md](listing-a-token.md#sweeping). To stop sweeping an asset,
`remove-sweep-policy -asset <chain_asset_id> -operator <you> -reason "<why>"`
stops it from the lane's next tick; a native coin's is refused while a token
of its network is swept.

## 7. Acceptance

Count the Ethereum and BSC treasuries once you have funded them (section 3).
Their history cannot be proven on mainnet, so their balances count only from a
first Count: `fiatless history` lists each as a treasury whose history the
network cannot prove, which is how these networks are, not a failure. In the
console open Blockchains, then Ethereum, and beside each asset of the treasury
press **Count…** where its funding shows as not counted, or **Start counting…**
where nothing is uncounted; then do the same for BSC. A Count asks you to type
the amount back and a reason, and is audited. After it, top-ups count by
themselves. If the Tron page offers either button, count there too.

Before you take traffic, all of these must hold:

- `/readyz` answers `ready`, and its `chains` check names no network.
- Its `money_lanes` check begins `enabled: EVM (Ethereum/BSC), Tron` and
  names no network after `sweeping nothing on these networks`: a network whose
  sweep lane could not start is named there with why, while the check stays
  `ok`; fix each and recreate the `api` with `up -d --force-recreate api`. A
  first start that composed nothing also answers `ready`, saying `no chain
  is enabled` there: that is not acceptance. Nor is a network it names as
  `halted by a treasury binding this seed does not derive` (section 4).
- `GET /api/v1/networks` lists TRON, Ethereum and BNB Smart Chain (codes
  `tron`, `ethereum` and `bsc`), each with `testnet` false and with the
  `confirmations.required` section 3 approved.
- `GET /api/v1/assets` lists the five tokens with deposits and withdrawals
  on.
- The console's Ethereum and BSC pages offer neither **Count…** nor **Start
  counting…** beside a treasury asset.
- `fiatless history` shows Tron with `RETRYING` 0 and `FAILED` 0 once the
  treasury's first walk has run: a `TRONSCAN_BASE_URL` that never answers
  waits there, named in the job's `last_error`, instead of failing.

## 8. Upgrades

Upgrading from a release before migration 101 (or rolling back past it), stop
every old `api` replica before a new one starts. In an overlap a reorg can halt
a network's scanner with `reorg_projection_failed`; once one release runs,
clear it as [halted-chain-recovery.md](halted-chain-recovery.md) describes. The
deploy runbook has the details.

Roll back with the previous image; the schema only moves forward
([production-deploy-and-rollback.md](production-deploy-and-rollback.md#rollback)).
An image older than the schema keeps running but answers `/readyz` 503.

## 9. The database: point-in-time recovery, statistics, locks

Fiatless ships no backup tooling, and a dump alone loses everything since it
was taken: payouts made after it would be paid again, and deposit addresses
issued after it handed out again. A restored database holds payouts, sweeps
and new addresses until an operator has matched every such transfer and set
every network's index floor
([Recovering after a restore](backup-restore-and-pitr.md#recovering-after-a-restore)),
so the older the dump, the more of that work, and the addresses issued after it
stay unwatched until re-created by hand. Declare every restore with
`recovery-begin` before the api starts: a disk or volume snapshot, a storage
clone or a copy of the data directory keeps the cluster's identity and holds
nothing by itself. Before you take traffic, run the database as a
managed service with point-in-time recovery, or with pgBackRest, WAL-G or
Barman archiving its WAL; a scheduled dump is only an archive copy beside it.
Recreate the roles with `bootstrap-db-roles.sh` when you restore a dump, and
test a restore on a schedule. See
[backup-restore-and-pitr.md](backup-restore-and-pitr.md) for the requirements,
the options and what a restore of Fiatless needs.

Keep autovacuum on: the write, confirmation and incident paths plan on its
statistics. After provisioning thousands of deposit addresses at once, run
`ANALYZE wallets, wallet_meta, deposit_wallets` as the schema owner; until
autovacuum or that ANALYZE runs, a block paying 16,000 of them took 13 s to
write on a test database (2026-11-09).

PostgreSQL's default `max_locks_per_transaction` (64) holds what Fiatless
takes: a write takes one naming lock per asset it pays addresses that did not
request it, and a confirmation at most 1,000 wallet locks before it locks the
incidents table instead. If a lane or the api log says `out of shared memory`
(SQLSTATE 53200), the lock table is full and every session needing a lock
fails, on every network: follow
[runbook 5A](canonical-evm-runtime-provisioning.md#a-lane-failing-with-out-of-shared-memory).
Raising the setting (for example to 256) takes a server restart, or the
parameter group on a managed service, and a standby needs the same or a higher
value than its primary.

## 10. What this release leaves to you

- **Payout limits.** Fiatless sets no limit per payout or per day. Keep in
  each treasury only what you are prepared to see paid out, and watch the
  payouts in the console.
- **An API rate limit.** None exists: the API limits no request rate of its
  own. Decide the limits per key and per address and enforce them in front of
  the API, at the TLS terminator or a proxy.
- **Dust at addresses that did not request it.** Every arrival of an active
  asset at an address that did not request it opens an
  `UnrequestedArrivalsOpen` incident until an operator decides it, and there
  is no minimum below which none opens: Tron address-poisoning dust opens one
  per poisoned address.
- **Seeds held in the process.** The `api` holds each network's seed
  (section 2); no external signer (MPC, an HSM or a signing service) is
  supported yet.
- **Bitcoin, XRPL and Solana payouts and sweeping.** Refused on mainnet, so
  those networks run deposit-only there; a later release lifts the refusal for
  each once it passes its own testnet re-acceptance.
- **An independent security review.** None has been done yet; plan your own
  review of the money paths before you hold real funds.
