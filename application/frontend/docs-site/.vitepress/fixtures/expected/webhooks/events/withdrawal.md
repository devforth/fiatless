---
title: "Payout events"
---

# Payout events

Every `withdrawal.*` event: the fields its `data` can carry, then each event with an example from the catalog.

<StatusRail family="withdrawal" />

## Shared data {#data}

| Field | Type | Note |
|---|---|---|
| `withdrawal_id` | uuid | Same as aggregate_id. |
| `network_id` | uuid |  |
| `status` | enum | The payout status after this event. One of `queued`, `signing`, `broadcast`, `confirming`, `confirmed`, `failed`, `reconciliation_required`. |
| `transaction_id` | uuid | Optional. Omitted until linked. |
| `tx_hash` | string | Optional. Omitted until sent. |
| `failure_code` | string | Optional. Omitted unless failed. |
| `amounts` | object[] | The payout's asset and positive amount. |
| `amounts[].asset_id` | uuid |  |
| `amounts[].amount` | string | Decimal string in asset units. |
| `last_settled_status` | string | Optional. The status before the reorg; only in reorg events. |
| `generation` | integer | Optional. Only in reorg events. |
| `former_inclusion_block_hash` | string | Optional. Only in withdrawal.reorg_detected. |
| `inclusion_block_hash` | string | Optional. Only in the events that close a reorg. |

## withdrawal.queued {#withdrawal.queued}

createWithdrawal accepted the payout.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c08",
  "type": "withdrawal.queued",
  "aggregate_type": "withdrawal",
  "aggregate_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "schema_version": 1,
  "occurred_at": "2026-09-24T10:00:00Z",
  "data": {
    "withdrawal_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "queued",
    "amounts": [
      {
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "amount": "0.01"
      }
    ]
  }
}
```

## withdrawal.signing {#withdrawal.signing}

A worker is signing the payout.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c09",
  "type": "withdrawal.signing",
  "aggregate_type": "withdrawal",
  "aggregate_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "schema_version": 1,
  "occurred_at": "2026-09-24T10:00:01Z",
  "data": {
    "withdrawal_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "signing",
    "amounts": [
      {
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "amount": "0.01"
      }
    ]
  }
}
```

## withdrawal.broadcast {#withdrawal.broadcast}

A node accepted the signed transaction.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c10",
  "type": "withdrawal.broadcast",
  "aggregate_type": "withdrawal",
  "aggregate_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "schema_version": 1,
  "occurred_at": "2026-09-24T10:00:03Z",
  "data": {
    "withdrawal_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "broadcast",
    "tx_hash": "0x7d2e4f6a8b0c1d3e5f7a9b0c2d4e6f8a0b1c3d5e7f9a0b2c4d6e8f0a1b3c5d7e",
    "amounts": [
      {
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "amount": "0.01"
      }
    ]
  }
}
```

## withdrawal.confirming {#withdrawal.confirming}

The transaction is on chain, below the confirmation policy.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c11",
  "type": "withdrawal.confirming",
  "aggregate_type": "withdrawal",
  "aggregate_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "schema_version": 1,
  "occurred_at": "2026-09-24T10:01:00Z",
  "data": {
    "withdrawal_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "confirming",
    "transaction_id": "3b5d7f9a-1c2e-4a6b-8d0f-2a4c6e8a0b1d",
    "tx_hash": "0x7d2e4f6a8b0c1d3e5f7a9b0c2d4e6f8a0b1c3d5e7f9a0b2c4d6e8f0a1b3c5d7e",
    "amounts": [
      {
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "amount": "0.01"
      }
    ]
  }
}
```

## withdrawal.confirmed {#withdrawal.confirmed}

The payout arrived. This status is final.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c12",
  "type": "withdrawal.confirmed",
  "aggregate_type": "withdrawal",
  "aggregate_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "schema_version": 1,
  "occurred_at": "2026-09-24T10:10:00Z",
  "data": {
    "withdrawal_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "confirmed",
    "transaction_id": "3b5d7f9a-1c2e-4a6b-8d0f-2a4c6e8a0b1d",
    "tx_hash": "0x7d2e4f6a8b0c1d3e5f7a9b0c2d4e6f8a0b1c3d5e7f9a0b2c4d6e8f0a1b3c5d7e",
    "amounts": [
      {
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "amount": "0.01"
      }
    ]
  }
}
```

## withdrawal.failed {#withdrawal.failed}

The payout will not be sent. Read failure_code, then create a new payout to try again.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c13",
  "type": "withdrawal.failed",
  "aggregate_type": "withdrawal",
  "aggregate_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "schema_version": 1,
  "occurred_at": "2026-09-24T10:00:02Z",
  "data": {
    "withdrawal_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "failed",
    "failure_code": "insufficient_balance",
    "amounts": [
      {
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "amount": "0.01"
      }
    ]
  }
}
```

## withdrawal.attempts_exhausted {#withdrawal.attempts_exhausted}

Every attempt was spent and nothing was sent. Sent instead of withdrawal.failed.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c14",
  "type": "withdrawal.attempts_exhausted",
  "aggregate_type": "withdrawal",
  "aggregate_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "schema_version": 1,
  "occurred_at": "2026-09-24T11:00:00Z",
  "data": {
    "withdrawal_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "failed",
    "failure_code": "attempts_exhausted",
    "amounts": [
      {
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "amount": "0.01"
      }
    ]
  }
}
```

## withdrawal.reorg_detected {#withdrawal.reorg_detected}

A reorg removed the payout's settled transaction; its outcome is being re-established.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c15",
  "type": "withdrawal.reorg_detected",
  "aggregate_type": "withdrawal",
  "aggregate_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "schema_version": 1,
  "occurred_at": "2026-09-24T10:20:00Z",
  "data": {
    "withdrawal_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "reconciliation_required",
    "last_settled_status": "confirmed",
    "transaction_id": "3b5d7f9a-1c2e-4a6b-8d0f-2a4c6e8a0b1d",
    "tx_hash": "0x7d2e4f6a8b0c1d3e5f7a9b0c2d4e6f8a0b1c3d5e7f9a0b2c4d6e8f0a1b3c5d7e",
    "generation": 1,
    "former_inclusion_block_hash": "0x1f3a5c7e9b0d2f4a6c8e0b1d3f5a7c9e0b2d4f6a8c0e1b3d5f7a9c0e2b4d6f8a",
    "amounts": [
      {
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "amount": "0.01"
      }
    ]
  }
}
```

## withdrawal.reconfirmed {#withdrawal.reconfirmed}

After a reorg, the payout's transaction confirmed again.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c16",
  "type": "withdrawal.reconfirmed",
  "aggregate_type": "withdrawal",
  "aggregate_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "schema_version": 1,
  "occurred_at": "2026-09-24T10:30:00Z",
  "data": {
    "withdrawal_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "confirmed",
    "last_settled_status": "confirmed",
    "transaction_id": "3b5d7f9a-1c2e-4a6b-8d0f-2a4c6e8a0b1d",
    "tx_hash": "0x7d2e4f6a8b0c1d3e5f7a9b0c2d4e6f8a0b1c3d5e7f9a0b2c4d6e8f0a1b3c5d7e",
    "generation": 1,
    "inclusion_block_hash": "0x2e4a6c8e0b1d3f5a7c9e0b2d4f6a8c0e1b3d5f7a9c0e2b4d6f8a0c1e3b5d7f9a",
    "amounts": [
      {
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "amount": "0.01"
      }
    ]
  }
}
```

## withdrawal.refailed {#withdrawal.refailed}

After a reorg, the payout's failure stands.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c17",
  "type": "withdrawal.refailed",
  "aggregate_type": "withdrawal",
  "aggregate_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "schema_version": 1,
  "occurred_at": "2026-09-24T10:30:00Z",
  "data": {
    "withdrawal_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "failed",
    "last_settled_status": "failed",
    "transaction_id": "3b5d7f9a-1c2e-4a6b-8d0f-2a4c6e8a0b1d",
    "tx_hash": "0x7d2e4f6a8b0c1d3e5f7a9b0c2d4e6f8a0b1c3d5e7f9a0b2c4d6e8f0a1b3c5d7e",
    "generation": 1,
    "inclusion_block_hash": "0x2e4a6c8e0b1d3f5a7c9e0b2d4f6a8c0e1b3d5f7a9c0e2b4d6f8a0c1e3b5d7f9a",
    "amounts": [
      {
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "amount": "0.01"
      }
    ]
  }
}
```

## withdrawal.reorg_resolved {#withdrawal.reorg_resolved}

After a reorg, a payout that had not settled is on chain again; status says where it stands.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c19",
  "type": "withdrawal.reorg_resolved",
  "aggregate_type": "withdrawal",
  "aggregate_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "schema_version": 1,
  "occurred_at": "2026-09-24T10:30:00Z",
  "data": {
    "withdrawal_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "confirming",
    "last_settled_status": "confirming",
    "transaction_id": "3b5d7f9a-1c2e-4a6b-8d0f-2a4c6e8a0b1d",
    "tx_hash": "0x7d2e4f6a8b0c1d3e5f7a9b0c2d4e6f8a0b1c3d5e7f9a0b2c4d6e8f0a1b3c5d7e",
    "generation": 1,
    "inclusion_block_hash": "0x2e4a6c8e0b1d3f5a7c9e0b2d4f6a8c0e1b3d5f7a9c0e2b4d6f8a0c1e3b5d7f9a",
    "amounts": [
      {
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "amount": "0.01"
      }
    ]
  }
}
```
