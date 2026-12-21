---
title: "Payout events"
---

# Payout events

Every `payout.*` event: the fields its `data` can carry, then each event with an example from the catalog.

<StatusRail family="payout" />

## Shared data {#data}

| Field | Type | Note |
|---|---|---|
| `payout_id` | uuid | The payout's id, as getPayout takes it. |
| `external_id` | string | Optional. Your reference for the payout, as you sent it to createPayout; in every event of that payout. |
| `network_id` | uuid | The network's id, as listNetworks reports it. |
| `network` | string | The network's code, such as tron. |
| `asset_id` | uuid | The asset's id, as listAssets reports it. |
| `asset` | string | The asset's code, such as usdt. Two assets of one network can share a code; asset_id names the one. |
| `amount` | string | The payout's amount, a decimal string in the asset's own units. |
| `status` | enum | The payout's status after this event. No event announces signing. One of `needs_approval`, `queued`, `broadcast`, `confirming`, `confirmed`, `failed`, `reorged`. |
| `approval_reason` | string | Optional. Why the install held the payout for approval, as getPayout says, such as a limit it would pass or a new address; in every event of a payout that waited. |
| `transaction_id` | uuid | Optional. The id of the payout's transaction, once linked. |
| `tx_hash` | string | Optional. The payout's transaction hash, once broadcast. |
| `failure` | object | Optional. Why the payout failed, while it is failed, and under reorged for a payout that had failed. |
| `failure.code` | string | Such as insufficient_balance, or attempts_exhausted when every attempt was spent. |
| `failure.message` | string | For people; branch on code. |

## payout.needs_approval {#payout.needs_approval}

The install's payout approval held the payout, and approval_reason says why; one that starts with new address waits because the payouts to addresses the install has not paid before passed the operator's budget for them in the last 24 hours. Nothing is sent until the operator approves it, and payout.queued follows, or rejects it, and payout.failed follows with rejected_by_operator.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "617737b5-9111-51eb-a87c-1072dc7ed7be",
  "type": "payout.needs_approval",
  "occurred_at": "2026-12-09T07:41:52.840157Z",
  "data": {
    "payout_id": "ecac1b9d-5ba0-533b-a7b4-4ec70a0228c8",
    "external_id": "payout-8843",
    "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
    "network": "bitcoin",
    "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
    "asset": "btc",
    "amount": "0.01",
    "status": "needs_approval",
    "approval_reason": "every payout needs an operator's approval"
  }
}
```

## payout.queued {#payout.queued}

createPayout accepted the payout, or the operator approved one that waited for approval.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "d966c553-8339-54fd-9b2d-10c80715fdc7",
  "type": "payout.queued",
  "occurred_at": "2026-12-09T07:41:52.195156Z",
  "data": {
    "payout_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "external_id": "payout-8842",
    "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
    "network": "bitcoin",
    "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
    "asset": "btc",
    "amount": "0.1",
    "status": "queued"
  }
}
```

## payout.broadcast {#payout.broadcast}

A node accepted the signed transaction, which tx_hash names.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "c6063e3b-c798-5a7a-9b26-4165343c628c",
  "type": "payout.broadcast",
  "occurred_at": "2026-12-09T07:12:03.905512Z",
  "data": {
    "payout_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "external_id": "payout-8842",
    "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
    "network": "bitcoin",
    "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
    "asset": "btc",
    "amount": "0.1",
    "status": "broadcast",
    "tx_hash": "36404c6d342f95f4149852454ba24ffdd1045292e571f59eb7896cf94939de77"
  }
}
```

## payout.confirming {#payout.confirming}

The transaction is on chain and matched to the payout; payout.confirmed, or payout.failed if it moved nothing, reverted or an operator rules it undelivered, follows once it meets the network's confirmation policy and settles. A transfer the chain leaves unclear settles only once an operator rules on it.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "68f06ab9-4788-5e15-86fc-f413c47444bd",
  "type": "payout.confirming",
  "occurred_at": "2026-12-09T07:21:12.660048Z",
  "data": {
    "payout_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "external_id": "payout-8842",
    "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
    "network": "bitcoin",
    "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
    "asset": "btc",
    "amount": "0.1",
    "status": "confirming",
    "transaction_id": "3b5d7f9a-1c2e-4a6b-8d0f-2a4c6e8a0b1d",
    "tx_hash": "36404c6d342f95f4149852454ba24ffdd1045292e571f59eb7896cf94939de77"
  }
}
```

## payout.confirmed {#payout.confirmed}

The payout arrived. This status is final unless a reorganisation includes the payout's transaction again and it fails there; payout.failed then follows.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "bcc6a992-7e80-5db0-a800-e7f0ed78e218",
  "type": "payout.confirmed",
  "occurred_at": "2026-12-09T08:12:30.477191Z",
  "data": {
    "payout_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "external_id": "payout-8842",
    "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
    "network": "bitcoin",
    "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
    "asset": "btc",
    "amount": "0.1",
    "status": "confirmed",
    "transaction_id": "3b5d7f9a-1c2e-4a6b-8d0f-2a4c6e8a0b1d",
    "tx_hash": "36404c6d342f95f4149852454ba24ffdd1045292e571f59eb7896cf94939de77"
  }
}
```

## payout.failed {#payout.failed}

The amount did not leave, and failure.code says why, attempts_exhausted when every attempt was spent, failed_by_operator when an operator failed a payout that could never be paid and rejected_by_operator when an operator rejected one that waited for approval. Create a new payout to try again. If a reorganisation includes a failed payout's transaction again and it succeeds there, payout.confirmed follows.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "6b25b378-88d6-5b9b-9faa-3f3b52bbfd9d",
  "type": "payout.failed",
  "occurred_at": "2026-12-09T07:30:01.33847Z",
  "data": {
    "payout_id": "262b6a34-68c3-5714-823f-572401cf9770",
    "external_id": "payout-8849",
    "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
    "network": "bitcoin",
    "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
    "asset": "btc",
    "amount": "0.6",
    "status": "failed",
    "failure": {
      "code": "insufficient_balance",
      "message": "insufficient confirmed balance for the payout"
    }
  }
}
```

## payout.reorg_detected {#payout.reorg_detected}

A reorganisation removed the payout's transaction; the payout shows reorged until that transaction confirms again, or until the case ends without it (the send proven absent and the payout sent again or failed, another version of a Bitcoin payout settling it, or an operator closing the case), when the payout shows its own status. No event says the case ended, but a step that also settles or fails the payout sends payout.confirmed or payout.failed as usual. A settled payout whose transaction confirms again with the other outcome takes it, and payout.failed or payout.confirmed says so.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "e6f8c87b-e0a7-5c42-8eb0-99a973af6671",
  "type": "payout.reorg_detected",
  "occurred_at": "2026-12-09T08:20:44.391026Z",
  "data": {
    "payout_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "external_id": "payout-8842",
    "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
    "network": "bitcoin",
    "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
    "asset": "btc",
    "amount": "0.1",
    "status": "reorged",
    "transaction_id": "3b5d7f9a-1c2e-4a6b-8d0f-2a4c6e8a0b1d",
    "tx_hash": "36404c6d342f95f4149852454ba24ffdd1045292e571f59eb7896cf94939de77"
  }
}
```

## payout.reorg_resolved {#payout.reorg_resolved}

After a reorganisation, the payout's transaction is on chain again with the outcome it had, and status says where the payout stands, as before the reorganisation.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "aa091708-ae2f-5fe6-80a2-d0c8dbba4148",
  "type": "payout.reorg_resolved",
  "occurred_at": "2026-12-09T08:31:09.556271Z",
  "data": {
    "payout_id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
    "external_id": "payout-8842",
    "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
    "network": "bitcoin",
    "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
    "asset": "btc",
    "amount": "0.1",
    "status": "broadcast",
    "transaction_id": "3b5d7f9a-1c2e-4a6b-8d0f-2a4c6e8a0b1d",
    "tx_hash": "36404c6d342f95f4149852454ba24ffdd1045292e571f59eb7896cf94939de77"
  }
}
```
