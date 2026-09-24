---
title: "Payment events"
---

# Payment events

Every `transaction.*` event: the fields its `data` can carry, then each event with an example from the catalog.

<StatusRail family="transaction" />

## Shared data {#data}

| Field | Type | Note |
|---|---|---|
| `transaction_id` | uuid | Same as aggregate_id. |
| `network_id` | uuid |  |
| `tx_hash` | string |  |
| `status` | enum | One of `confirmed`, `reverted`. |
| `amounts` | object[] | Optional. The signed change to the install's funds per asset; omitted when nothing the install owns moved. |
| `amounts[].asset_id` | uuid |  |
| `amounts[].amount` | string | Decimal string in asset units. |
| `inclusion_block_hash` | string | Optional. Only in transaction.confirmed. |
| `former_inclusion_block_hash` | string | Optional. Only in transaction.reverted. |
| `canonicality_generation` | integer |  |
| `reorg_generation` | integer | Optional. Present once a payout's transaction was reorganised. |

## transaction.confirmed {#transaction.confirmed}

The transaction met its network's confirmation policy.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c06",
  "type": "transaction.confirmed",
  "aggregate_type": "chain_transaction",
  "aggregate_id": "8d4e1f22-0c9a-4b3e-9d17-5a6b7c8d9e0f",
  "schema_version": 1,
  "occurred_at": "2026-09-24T09:20:00Z",
  "data": {
    "transaction_id": "8d4e1f22-0c9a-4b3e-9d17-5a6b7c8d9e0f",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "tx_hash": "0x4a8f1c2d3e5b6a7980c1d2e3f4a5b6c7d8e9f00112233445566778899aabbccd",
    "status": "confirmed",
    "amounts": [
      {
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "amount": "12.5"
      }
    ],
    "inclusion_block_hash": "0x9c1e5f0a7b3d2c4e6f8a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e",
    "canonicality_generation": 0
  }
}
```

## transaction.reverted {#transaction.reverted}

A reorganisation removed the confirmed transaction; it can confirm again later.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c07",
  "type": "transaction.reverted",
  "aggregate_type": "chain_transaction",
  "aggregate_id": "8d4e1f22-0c9a-4b3e-9d17-5a6b7c8d9e0f",
  "schema_version": 1,
  "occurred_at": "2026-09-24T09:31:00Z",
  "data": {
    "transaction_id": "8d4e1f22-0c9a-4b3e-9d17-5a6b7c8d9e0f",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "tx_hash": "0x4a8f1c2d3e5b6a7980c1d2e3f4a5b6c7d8e9f00112233445566778899aabbccd",
    "status": "reverted",
    "former_inclusion_block_hash": "0x9c1e5f0a7b3d2c4e6f8a0b1c2d3e4f5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e",
    "canonicality_generation": 1
  }
}
```
