# Adding an EVM chain from the console

The **Add EVM Chain** dialog on the Blockchains screen stages one EIP-155
network: it writes the `coins`, `chains`, `blockchains` and native `tokens`
rows for the chain, with a schema-v1 `blockchains.meta` that names three
deployment-owned profiles. Nothing goes live on Save. The running backend does
not hot-load a chain; the next controlled restart admits every staged row that
resolves and leaves out, naming it in `/readyz`, one that does not (see
"Activate" below). This is testnet only: `POST /api/v1/blockchains` is not
mounted on mainnet, and mainnet networks are provisioned by
[`canonical-evm-runtime-provisioning.md`](canonical-evm-runtime-provisioning.md).

```
console dialog  →  POST /admin/api/blockchains (audited, operator role)
                →  POST /api/v1/blockchains    (backend, admin:chains scope)
                →  profile resolution, eth_chainId preflight, four rows in one transaction
                →  202 pending_restart
restart         →  signer binding, runtime identity, policy, allowlist, scanner tasks
```

## Before you start

Everything below is enforced by the backend. The dialog can only report a
refusal; it cannot supply any of it.

1. **`MODE=testnet`** on the backend. On mainnet the route does not exist.
2. **The console's `FIATLESS_API_KEY`** matches an `API_AUTH_KEYS_JSON` entry
   whose scopes include `admin:chains`. `application/deploy/local/compose.yml`
   already does this.
3. **The three profile catalogs on the backend process**, each with
   `"environment":"testnet"`, and the environment variables they name. The
   dialog sends only the profile `id`s; every endpoint and secret comes from
   here. The node profile's `chain_id` must equal the chain you are adding.

   ```sh
   EVM_DYNAMIC_SIGNER_PROFILES_JSON='[{"id":"amoy-signer","environment":"testnet","mnemonic_env":"AMOY_WALLET_MNEMONIC"}]'
   EVM_DYNAMIC_NODE_PROFILES_JSON='[{"id":"amoy-node","environment":"testnet","chain_id":80002,"provider":"approved-rpc","rpc_url_env":"AMOY_RPC_URL","rps":10}]'
   EVM_DYNAMIC_INDEXER_PROFILES_JSON='[{"id":"amoy-indexer","environment":"testnet","provider":"etherscan_v2","base_url":"https://api.etherscan.io/v2/api","api_key_env":"AMOY_INDEXER_API_KEY","rps":2}]'
   AMOY_WALLET_MNEMONIC='<valid BIP-39 phrase>'
   AMOY_RPC_URL='https://<node that serves chain 80002>'
   AMOY_INDEXER_API_KEY='<Etherscan V2 key>'
   ```

   A private or `localhost` RPC URL is refused unless
   `EVM_DYNAMIC_ALLOW_PRIVATE_ENDPOINTS=true`. End the node's variable in `_URL`, as
   here: only then is its `_FILE` form read, and a mainnet node profile with
   another name is refused (testnet warns). The provider must be `etherscan_v2`.
   The local compose stack sets none of these: add them to the `fiatless`
   service before opening the dialog, or every Save is refused with
   `dynamic EVM signer profile "…" is unavailable for testnet`.
4. **The node is up and serves that chain.** Save calls `eth_chainId` on the
   node profile's URL and refuses within 15 s if it does not answer with the
   selected chain ID. Nothing is written when it does not.
5. **`EVM_CANONICAL_TERMINAL_VERIFIER=node_state`** (or
   `provider_boundary_block`). It has no code default; without it the restart
   leaves every EVM network out, each named in `/readyz`, while the other
   chains run. `node_state` proves each wallet from the chain's own node and
   asks the indexer nothing; the chain still needs the indexer profile from
   item 3, and its key must resolve.
6. **The backend can reach `https://chainid.network`.** The dialog's chain
   list is fetched from there (cached for an hour). Without egress the dialog
   opens with "Could not load the chain registry".
7. **A console user with the `operator` role.** `blockchains.configure` is
   operator-only; observers and security admins get 403.
8. The chain is not 1, 56, 97 or 11155111 (built-in Ethereum/BSC), and its
   native asset has 18 decimals.
9. **With `EVM_OUTBOUND_ENABLED=true`, a policy for the chain.** Add its entry
   to `EVM_OUTBOUND_POLICIES_JSON` before the restart, in either order with
   Save: an entry for a chain that is not staged is ignored with a warning.
   Without one the restart leaves this network out (`missing EVM outbound
   policy`) and runs every other network. An entry that does not decode (a
   misspelled field, a missing or quoted `chain_id`) counts as missing, and the
   log names it: `EVM outbound policy skipped`. A value that is not a JSON
   array at all, such as one with a trailing comma, keeps every EVM network's
   deposits and turns EVM payouts and sweeping off (`EVM payouts and sweeping
   are off` in `/readyz`) until it is fixed and the `api` recreated.
10. Fewer than 32 staged EVM networks. A restart admits none past 32, so Save
    refuses a 33rd with `Dynamic EVM network limit reached`.

## In the console

1. Open **Blockchains** in the sidebar and click **Add EVM Chain**.
2. Pick the chain. The list is searchable by name or chain ID.
3. Type the three profile IDs exactly as they appear in the catalogs.
4. Leave **Coin type** at 60 unless the custody decision for this deployment
   says otherwise. Every EVM wallet and both built-in networks derive with 60;
   the registry's own value (966 for Polygon, 1 for testnets, absent for Base)
   is a label, not a derivation path. The treasury address derived at this
   coin type is bound immutably on the first restart.
5. **Save.** The dialog stays open and reports one line:

   - `<chain> is staged as blockchain <uuid> (pending_restart)` — done.
     **Close** reloads the list, where the chain appears with network `EVM`.
     An `audit_events` row `admin_console.blockchains.configure` names you and
     the profile IDs (Audit Events in the sidebar).
   - `Invalid dynamic EVM configuration: dynamic EVM <signer|node|indexer>
     profile "x" is unavailable for testnet` — that `id` is not in the
     catalog for testnet, or the node profile's `chain_id` differs (the node
     message ends `for testnet chain <id>`). Fix the catalog or the typing.
   - `… profile "x" <mnemonic|RPC|API-key> reference is unresolved` — the
     profile exists but the environment variable it names is unset.
   - `Dynamic EVM node preflight failed: node profile "x" did not report chain
     ID <id> within 15s` — the node is down, on another chain, or slow. The
     detail is in the backend log under `request failed`.
   - `Dynamic EVM configuration conflicts with the existing chain` — the chain
     is already staged with different profiles. Saving the same profiles again
     is harmless and answers 202 again.

## Activate: restart the backend

On startup the backend loads every active `blockchains` row with network
`EVM`, and for each one: decodes the metadata, resolves the three profiles,
asks the node for `eth_chainId`, derives the treasury address from the signer
profile at the chosen coin type, writes the immutable `chain_signer_bindings`
row at its first start, in both modes ([signer-binding-provisioning.md](signer-binding-provisioning.md)
says how to check it before funding the treasury, or bind it first), seeds the
`eip155:<chain id>` runtime identity, the confirmation policy
(`EVM_CANONICAL_CONFIRMATIONS`) and allowlist revision 1 with the native
asset, and schedules the live, confirmation and watchdog tasks. A row that
fails any of these steps only leaves its own network out: metadata or
profiles that do not resolve (for example a missing indexer key), a node that
is unreachable or answers for another chain, no valid outbound policy while
payouts are on, or a runtime that cannot be provisioned. The backend starts
with every other network and chain, `/readyz` answers `degraded` naming the
network and why, and the next restart tries it again. A signer binding its
seed does not derive halts the network instead: it keeps scanning and
crediting the addresses it handed out, issues no new one, pays nothing and
sweeps nothing, and `/readyz` stays `ready`, naming it on `money_lanes`.

Restart every replica. Where you changed a setting, such as an
`EVM_OUTBOUND_POLICIES_JSON` entry, recreate it instead with `docker compose
--env-file /path/to/operator.env -f compose.yml up -d --force-recreate api`: a
`restart` keeps the old environment file. Once one replica has provisioned the network, a replica
still running from before names it on `/readyz` as `scanned before but not run
here` until it restarts too.

## Verify it is live

- `GET /readyz` on the backend answers `ready`. A `degraded` answer whose
  `chains` check names `network eip155:<chain id>` gives the reason the chain
  was left out; fix it and restart, recreating the `api` as above if the fix
  changed a setting.
- **Chain Sync** in the sidebar shows a checkpoint whose `blockchain_id` is
  the uuid from the Save message, with `scanner_stale = false` and a
  `next_position` that advances.
- Or in SQL:

  ```sql
  SELECT b.name, i.namespace || ':' || i.reference AS caip2,
         s.signer_profile, s.main_address, c.next_position, c.scanner_stale
    FROM blockchains b
    JOIN chain_runtime_identities i ON i.blockchain_id = b.id
    JOIN chain_signer_bindings     s ON s.blockchain_id = b.id
    LEFT JOIN chain_sync_checkpoints c ON c.blockchain_id = b.id
   WHERE b.network = 'EVM';
  ```

- Deposits: `POST /api/v1/wallets` with the new network id allocates an
  address the scanner credits. Withdrawals follow `EVM_OUTBOUND_ENABLED`: while
  it is on, the network pays out under its own policy (item 9). Sweeping needs
  `EVM_SWEEP_ENABLED` and the asset's sweep policy.

## Undo

There is no console-side undo and no delete. To keep a staged chain out of
the next restart, an operator with database access sets
`chains.is_active = false` for code `evm-<chain id>`; startup only admits
blockchains whose chain is active. Its outbound policy may stay; it is
ignored while the chain is inactive. Rows a restart already wrote — the signer
binding, runtime identity and allowlist revision — are immutable and stay.
