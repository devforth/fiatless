# Provisioning a mainnet signer binding

You are here because a mainnet chain was left out at startup, and `/readyz`
and the log name it with:

```
mainnet network requires an explicitly provisioned signer binding: blockchain <uuid>
has no chain_signer_bindings row
```

That refusal is deliberate. This runbook is how you satisfy it.

## What the row means

`chain_signer_bindings` records, for one network, **which key material produces
the treasury address and what that address is**. It is:

- **one row per network** — `blockchain_id` is the primary key;
- **immutable** — a trigger rejects `UPDATE` and `DELETE`;
- **an inner join in withdrawal admission** on Tron, Bitcoin, Solana and XRPL,
  and in Bitcoin's treasury UTXO ingestion.

Without it, every withdrawal on that network is refused as "not admitted" — the
same error an allowlist miss produces, which sends you to look at asset
configuration for a custody problem.

## Why mainnet will not create it for you

Writing this row is a one-way door. There is no `UPDATE`. If the address is
wrong, the network is permanently bound to funds this deployment may not
control, and the only recovery is to abandon the `blockchain_id` and re-provision
a new one — which orphans every deposit address already issued under it.

Testnet auto-activates because nothing there is customer money. Mainnet is a
reviewed act.

## Before you write anything

Derive the address the running configuration will actually sign with, and check
it against what you expect. The binding must record what the process derives,
not what a document says it should be.

```bash
# Start the process with the mainnet mnemonic configured. It leaves the chain
# out, and the refusal names the blockchain_id you need.
docker compose --env-file /path/to/operator.env -f compose.yml logs api |
  grep -E 'requires an explicitly provisioned (mainnet )?signer binding'
```

Then derive index 0 independently — from a hardware wallet, an offline
derivation tool, or a second implementation — and confirm the two agree. **Do
not skip this.** A binding that records an address the process cannot sign for
produces withdrawals that are admitted and then fail at broadcast, after the
ledger has already reserved the funds.

## The values

| Column | Value | Notes |
|---|---|---|
| `blockchain_id` | from the refusal message | |
| `signer_profile` | `local` | in-process mnemonic. A KMS deployment uses its own identifier. Must match `^[a-z][a-z0-9._-]{0,99}$` |
| `derivation_scheme` | `bip44` for Tron / Solana / XRPL; `bip86` for Bitcoin P2TR; `bip84` for Bitcoin P2WPKH | must match `BITCOIN_WALLET_ADDRESS_TYPE` |
| `coin_type` | Tron `195`, Bitcoin `0`, Solana `501`, XRPL `144` | SLIP-44, and it is what the code derives with — Bitcoin uses `0` on every network |
| `main_address` | the index-0 address you verified | case significant on every chain except EVM |
| `main_derivation_path` | the path that produced it | e.g. `m/44'/195'/0'/0/0` |
| `activated_at` | `CURRENT_TIMESTAMP` | must be `>= created_at` |
| `created_by` | your operator identity | audit evidence |
| `change_reason` | why this binding exists | audit evidence |

## The insert

Run as `fiatless_schema_owner`, with two people present.

```sql
BEGIN;

-- Confirm you are about to bind the network you think you are.
SELECT b.id, b.name, b.network, i.namespace, i.reference
  FROM blockchains b
  LEFT JOIN chain_runtime_identities i ON i.blockchain_id = b.id
 WHERE b.id = '<blockchain_id>';

INSERT INTO chain_signer_bindings (
    blockchain_id, signer_profile, derivation_scheme, coin_type,
    main_address, main_derivation_path,
    activated_at, created_by, change_reason
) VALUES (
    '<blockchain_id>', 'local', '<scheme>', <coin_type>,
    '<verified_address>', '<derivation_path>',
    CURRENT_TIMESTAMP, '<operator>', '<reason>'
);

-- Read it back BEFORE committing. There is no UPDATE after this.
SELECT * FROM chain_signer_bindings WHERE blockchain_id = '<blockchain_id>';

COMMIT;
```

## After

Restart the process. It now **verifies** the row against the configuration on
every startup and leaves the chain out if any field differs:

```
signer binding does not match this deployment's custody identity
```

That is the changed-mnemonic alarm. If you see it, **do not edit the row** — it
is the record of where the funds actually are. The running configuration is what
is wrong, or the mnemonic changed and existing deposits are no longer reachable
from it. Stop and investigate before restarting with different key material.

## Related

- `internal/chainsync/provisioning/signer.go` — the verification logic.
- `docs/runbooks/mainnet-launch-checklist.md`, section 4 — the statement for
  the pilot's Tron, Ethereum and BSC treasuries, which supplies their profile,
  coin type and path and refuses an address of the wrong shape.
- `docs/runbooks/canonical-evm-runtime-provisioning.md` — EVM provisions its
  binding through the dynamic-network path instead; the same mainnet refusal
  applies.
