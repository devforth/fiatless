# Listing a token runbook

Adding a token is two audited operator actions, in this order. Neither is
reachable from the API: listing an asset decides what this deployment will
accept and pay out, and that is a decision a person makes.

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
- its **decimals**, from the token itself, not from a listing site;
- the **ledger coin** it settles as, by code (`SELECT code, name FROM coins`);
- a canonical scanner that is running for that chain. Activation records the
  position it was verified at, and a halted or unscanned chain has no honest
  answer to give.

Verify the contract independently first. The address is the asset's identity
forever: `chain_assets` rows are immutable and allowlist revisions cannot be
deleted, only superseded. A wrong address means a superseding revision and a
permanent record of the mistake.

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

This publishes a new allowlist revision containing every asset already live
plus this one — a manifest is a complete snapshot, not a delta — and creates
the asset in `pending_validation` with deposit, withdraw and sweep all off.
Running it twice is safe: the second run reports the asset was already
admitted and publishes nothing.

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

Grant only the capabilities you mean: `-deposit`, `-withdraw`, `-sweep`. The
command reads the chain's own ingested position and records it as the
verification point, so the asset always carries the real chain position it was
approved at.

It refuses when the asset was never admitted, when it is already active, when
it is quarantined or rejected (re-admit instead), and when the chain is halted
or has ingested nothing.

## Verifying

```sql
SELECT state, deposit_enabled, withdraw_enabled, sweep_enabled,
       verified_position, verification->>'source'
  FROM chain_asset_states WHERE chain_asset_id = '<id>';

SELECT actor_id, action, occurred_at, metadata->>'reason'
  FROM audit_events WHERE target_id = '<id>' ORDER BY occurred_at;
```

The asset also appears in the operator console under **Chains → assets** and
its activation in **Audit Events**.

## Turning a token off

There is no `disable-asset` yet. Closing an asset is a quarantine decision with
its own consequences for in-flight withdrawals, and it is not yet implemented —
if you need it now, an operator with schema-owner access must set
`chain_asset_states.state` and clear the capability flags by hand, and should
record why in `audit_events` in the same transaction.
