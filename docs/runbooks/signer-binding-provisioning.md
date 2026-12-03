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
  `UPDATE` but the one the console's start-over door makes, which records the
  binding it replaced in `chain_signer_binding_revisions` in the same
  transaction (see
  [Start the network over with the current seed](#start-the-network-over-with-the-current-seed));
- **an inner join in withdrawal admission** on Tron, Bitcoin, Solana and XRPL,
  and in Bitcoin's treasury UTXO ingestion.

| Column | What the start or the command writes |
|---|---|
| `signer_profile` | `local` (the in-process seed) on Tron, Bitcoin, Solana and XRPL; `ethereum-env` and `bsc-env` on Ethereum and BSC; the signer profile's id on a network added from the console |
| `derivation_scheme` | `bip44`, except Bitcoin: `bip86` for P2TR, `bip84` for P2WPKH, per `BITCOIN_WALLET_ADDRESS_TYPE` |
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
  /app/fiatless bind-treasury -network <network_id> -address <treasury_address> \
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

## A treasury used before Fiatless

Once a network is bound, at its first start and after it starts over, the
`api` reads the bound treasury on chain as it stood when the scanner first saw
the binding: on an EVM network whether it had sent a transaction or held code,
and on Tron, XRPL, Solana and Bitcoin whether it had any activity at all (an
account permission, a regular key or signer list, or a token delegate can
only exist on an account that had some). When it had, the network's page says
**Used before Fiatless** and the log names what was found
(`treasury used before Fiatless`). Nothing is refused: the network runs as
before.

The risk is a seed someone else held: a permit or permission they signed
before Fiatless can still move the treasury's money. No reading on chain rules
out an EIP-2612 permit signed off chain, so a treasury that reads as fresh is
safe only when nobody else ever held its seed. If the warning names a
treasury you funded yourself before the first start, it is that funding. If
anyone else could have held the seed, move the treasury's money to a treasury
from a seed nobody else has held.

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
are. The banner offers two ways on: restore the seed, or start the network
over with the seed the `api` holds now.

### Restore the seed

Put the seed and passphrase that derive the bound treasury (the banner names
it) back in your secret manager and recreate the `api` as above; the network
runs in full again, with everything it held.

### Start the network over with the current seed

When the seed the `api` holds now is the one to keep, for example because the
first start used a staging seed or a test network was reset, a security_admin
presses **Start this network over with this seed…** on the banner. Back up the
database first. The dialog lists what goes: the network's customer addresses,
payments, payouts and sweeps, and, per asset, what the ledger counts and what
the old treasury and the old customer addresses were last read to hold. Type
the network's name exactly as shown and a reason.

In one transaction the door removes every row of that network but its
configuration (its listed assets, its runtime identity, the treasury binding
and its history, the confirmation, fee and sweep policies set on it, and the
address derivation index, so no customer address is ever issued twice): the
customer addresses and the wallets behind them, every transaction, payment,
payout and sweep, the ledger's accounts and postings, every reading, case and
checkpoint. Then it records the old binding and what the old treasury was last
read to hold (`chain_signer_binding_revisions`), binds the treasury the running
seed derives, and writes an audit row naming you, your reason and how many rows
each table lost (`chain_signer_binding.start_over`). No other network loses a
row. Restart the `api` (`docker compose restart api`): the network binds its new
root and treasury, and its scanner starts from the node's head.

After it:

- Coins at the old treasury and at the old customer addresses stay where they
  are, and only the old seed can move them. Keep that seed if any are worth
  moving.
- Your integration must create new customer addresses on this network: the old
  ones are gone, and nothing credits money sent to them any more.
- A removed payout's `external_id` stays taken: a merchant's retry of it is
  refused, never sent again.

The same door starts over a test network that was reset: its scanner halts
with `node_head_below_checkpoint` when the node no longer has the chain the
network was read on, and the red banner offers **Start this network over with
this seed…**. Press it only when the network itself was reset: a node that is
syncing from scratch or on another network halts the same way, and is fixed
instead, keeping every row ([halted-chain-recovery.md](halted-chain-recovery.md)).
A restart before you decide keeps the network as it stands: it starts halted,
scanning and sending nothing, `/readyz` names the halt under `money_lanes`, and
the banner still offers the door.
Its treasury stays bound and its rows go as above, with the old
treasury's readings; the next customer address continues the derivation index,
so no address is issued twice. Then restart the `api` as above (until you do,
the banner says the network was started over); its scanner starts from the
node's head.

The door refuses, changing nothing, while a payout or sweep on the network is
not finished (`payout_in_flight`): let it finish under the seed that signed it,
or fail it, first. It also
refuses when the network is neither halted nor reset, when the typed name
differs, and, with `network_busy`, when another write held the network's rows;
try again then.

A stored address that fails its own checksum, written by hand, halts its
network as `the bound treasury address was mistyped when bound; no seed
derives it`: no key material can fix that row. Start the network over with the
current seed on the banner, or, before the deployment takes any deposit,
recreate the launch database and let the start or the command bind it; never
edit the row.

## Related

- `internal/chainsync/provisioning/signer.go` — the comparison and the halt.
- `internal/ops/treasury_rebind.go` and the database functions
  `purge_network_data` and `rebind_chain_signer_binding` — the start-over door
  and what it refuses.
- [mainnet-launch-checklist.md](mainnet-launch-checklist.md), section 4 — the
  check of each treasury before it is funded.
- [canonical-evm-runtime-provisioning.md](canonical-evm-runtime-provisioning.md)
  — EVM writes its binding through the network admission path; the same rule
  applies.
