---
title: "Wallet events"
---

# Wallet events

Every `wallet.*` event: the fields its `data` can carry, then each event with an example from the catalog.

<StatusRail family="wallet" />

## Shared data {#data}

| Field | Type | Note |
|---|---|---|
| `wallet_id` | uuid | Same as aggregate_id. |
| `network_id` | uuid |  |
| `status` | enum | Optional. The address status after this event, or the history read's after wallet.history_sync.failed; omitted from wallet.allocation.requested. One of `queued`, `allocating`, `active`, `failed`. |
| `attempt` | integer | Optional. The allocation attempt; omitted from wallet.allocation.requested. |
| `external_id` | string | Optional. Only in wallet.allocation.requested. |
| `asset_ids` | uuid[] | Optional. Only in wallet.allocation.requested. |
| `history_job_id` | uuid | Optional. Only in wallet.history_sync.failed. |
| `code` | string | Optional. Why the history read failed; only in wallet.history_sync.failed. |

## wallet.allocation.requested {#wallet.allocation.requested}

createWallet queued the address; the event repeats the request.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c01",
  "type": "wallet.allocation.requested",
  "aggregate_type": "deposit_wallet",
  "aggregate_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "schema_version": 1,
  "occurred_at": "2026-09-24T09:00:02Z",
  "data": {
    "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "external_id": "8842",
    "asset_ids": [
      "311d52dc-f56b-40b3-b77d-b68fab806e29"
    ]
  }
}
```

## wallet.allocation.started {#wallet.allocation.started}

An attempt to derive the address began.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c02",
  "type": "wallet.allocation.started",
  "aggregate_type": "deposit_wallet",
  "aggregate_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "schema_version": 1,
  "occurred_at": "2026-09-24T09:00:03Z",
  "data": {
    "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "allocating",
    "attempt": 1
  }
}
```

## wallet.allocation.retry_scheduled {#wallet.allocation.retry_scheduled}

The attempt failed and will be retried; the address is queued again.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c03",
  "type": "wallet.allocation.retry_scheduled",
  "aggregate_type": "deposit_wallet",
  "aggregate_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "schema_version": 1,
  "occurred_at": "2026-09-24T09:00:04Z",
  "data": {
    "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "queued",
    "attempt": 1
  }
}
```

## wallet.activated {#wallet.activated}

The address is ready. The event carries no address; read it with getWallet.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c04",
  "type": "wallet.activated",
  "aggregate_type": "deposit_wallet",
  "aggregate_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "schema_version": 1,
  "occurred_at": "2026-09-24T09:00:08Z",
  "data": {
    "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "active",
    "attempt": 2
  }
}
```

## wallet.allocation.failed {#wallet.allocation.failed}

The address will not be created; getWallet shows the failure.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c05",
  "type": "wallet.allocation.failed",
  "aggregate_type": "deposit_wallet",
  "aggregate_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "schema_version": 1,
  "occurred_at": "2026-09-24T09:05:00Z",
  "data": {
    "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "status": "failed",
    "attempt": 3
  }
}
```

## wallet.history_sync.failed {#wallet.history_sync.failed}

The read of the address's earlier transactions gave up; the operator can resume it.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "5d0c2a8e-6f41-4b7a-9c35-1e2f3a4b5c18",
  "type": "wallet.history_sync.failed",
  "aggregate_type": "deposit_wallet",
  "aggregate_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "schema_version": 1,
  "occurred_at": "2026-09-24T09:40:00Z",
  "data": {
    "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "history_job_id": "2c7d4e19-8a3b-4f60-b1c2-5d9e0f7a3b01",
    "status": "failed",
    "code": "history_backfill_timeout"
  }
}
```
