# Treasury bindings

Each network's treasury is bound once, in `chain_signer_bindings`. The first
start writes the binding from the network's seed by itself, on mainnet and on
testnet alike; every later start compares its seed with it. You are here
because you want to check a binding before you fund a treasury, to bind one
yourself in a scripted install, or because `/readyz` names a network
`halted by a treasury binding this seed does not derive`.

## What the row means

`chain_signer_bindings` records, for one network, **which key material produces
the treasury address and what that address is**. It is:

- **one row per network** — `blockchain_id` is the primary key;
- **immutable outside its door** — a trigger rejects `DELETE`, and every
  `UPDATE` but the one the console's re-bind door makes, which records the
  binding it replaced in `chain_signer_binding_revisions` in the same
  transaction (see [Re-bind to the current seed](#re-bind-to-the-current-seed));
- **an inner join in withdrawal admission** on Tron, Bitcoin, Solana and XRPL,
  and in Bitcoin's treasury UTXO ingestion.

| Column | What the start or the command writes |
|---|---|
| `signer_profile` | `local` (the in-process seed) on Tron, Bitcoin, Solana and XRPL; `ethereum-env` and `bsc-env` on Ethereum and BSC; the signer profile's id on a network added from the console |
| `derivation_scheme` | `bip44`, except Bitcoin: `bip86` for P2TR, `bip84` for P2WPKH, `bip49` for P2SH, per `BITCOIN_WALLET_ADDRESS_TYPE` |
| `coin_type` | SLIP-44: Tron `195`, Ethereum and BSC `60`, Bitcoin `0` on every network, Solana `501`, XRPL `144`; a console-added network's `slip44` |
| `main_address` | the seed's index-0 address, as its family spells it (EVM in its EIP-55 mixed case) |
| `main_derivation_path` | the path that produced it, such as `m/44'/195'/0'/0/0` |
| `created_by` | `<owner>:first-start` or `application:first-start` when a start wrote it, `cli:<you>` when the command did |

## Check a treasury before you fund it

The first start binds whatever seed and passphrase the `api` holds. A wrong
secret there binds a treasury that is not your backup's, silently. So before
anything is sent to a treasury, derive the seed's index-0 address on an
offline machine with two independent tools, compare them character by
character, and run, in the `api` container:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml exec api \
  /app/fiatless bind-treasury -chain <blockchain_id> -address <treasury_address> \
  -operator <you> -reason "<why>"
```

It prints `already bound to <treasury_address>; nothing changed` when the
bound treasury is the one your tools derived. It refuses, changing nothing,
when the address fails its family's checksum (copy it again), or when the
seed in the `api` derives another address: then the `api` holds another seed
or passphrase than the one you reviewed. Send nothing to that treasury.
Before the deployment takes any deposit, correct the secret, recreate the
launch database (drop it and deploy again as
[production-deploy-and-rollback.md](production-deploy-and-rollback.md)
describes) and check again; once it holds deposits there is no such way back.

## Bind before the first start (scripted installs)

The same command on a network no start has bound yet writes the binding
itself, recording you and your reason on the row and in `audit_events`
(`chain_signer_binding.bind`). It covers every network: Tron, Ethereum, BSC,
Bitcoin, Solana, XRPL and the networks added from the console. It derives
index 0 from the seed and passphrase the `api` holds, as the `api` does, and
binds nothing unless your address is that one. The network must be in the
catalog: the first start of an `api` writes it, and the console writes a
network it adds. A network added from the console composes once the `api` is
recreated:

```sh
docker compose --env-file /path/to/operator.env -f compose.yml up -d --force-recreate api
```

## A start on another seed halts the network

At every start after the first, a seed, passphrase or Bitcoin address type
that derives another treasury than the bound one halts that network, and only
that network:

- it keeps scanning and crediting the deposit addresses it handed out before;
- it issues no new deposit address, pays nothing and sweeps nothing, and the
  merchant API refuses new addresses and payouts on it; payouts queued before
  the restart wait until the seed returns;
- every other network runs as before, and `/readyz` stays `ready`.

The console shows a red banner on Home and on the network's page, with the
bound treasury and the one this seed derives (both to a holder of
`custom:treasury.rebind`), and Prometheus fires `TreasuryBindingHalted`
(`fiatless_treasury_binding_halted`), naming the network, after five
minutes. `/readyz`'s `money_lanes` check names each halted network:

```
halted by a treasury binding this seed does not derive, ...: network
tron:0x2b6653dc is bound to treasury <bound>, and this seed derives <derived>
```

and the log names the settings it read and each field that differs, stored
against derived. **Do not edit the row**: it is the record of where the funds
are. Restore the seed and passphrase that derive the bound treasury in your
secret manager and recreate the `api` as above; the network runs in full again.

### Re-bind to the current seed

When the seed the `api` holds now is the one to keep, for example because the
first start used a staging seed, a security_admin presses **Re-bind to this
seed…** on the banner, types the last six characters of the new treasury and a
reason. In one transaction the door records the old binding and what the old
treasury was last read to hold (`chain_signer_binding_revisions`), binds the
treasury the running seed derives, points the network's root and main wallet at
it, drops the old treasury's custody readings, and writes an audit row
(`chain_signer_binding.rebind`). Then restart the `api`
(`docker compose restart api`); the network runs on the new treasury.

Coins at the old treasury stay there: this seed cannot pay them out. The
network's page lists them as left at the old treasury; move them to the new
treasury with the old seed, and count them there with Count….

The door refuses, changing nothing, while the bound seed's addresses or money
are still in play: customer addresses issued on the network
(`customer_addresses_issued`), money the ledger counts on it
(`ledger_counts_money`), a payout that is not finished (`payout_in_flight`) or
the bound treasury's history walk still running (`history_walk_running`). Restore
the right seed in those cases.

A stored address that fails its own checksum, written by hand, halts its
network as `the bound treasury address was mistyped when bound; no seed
derives it`: no key material can fix that row. Re-bind it to the current
seed on the banner, or, before the deployment takes any deposit, recreate the
launch database and let the start or the command bind it; never edit the row.

## Related

- `internal/chainsync/provisioning/signer.go` — the comparison and the halt.
- `internal/ops/treasury_rebind.go` and the database function
  `rebind_chain_signer_binding` — the re-bind door and what it refuses.
- [mainnet-launch-checklist.md](mainnet-launch-checklist.md), section 4 — the
  check of each pilot treasury before it is funded.
- [canonical-evm-runtime-provisioning.md](canonical-evm-runtime-provisioning.md)
  — EVM writes its binding through the network admission path; the same rule
  applies.
