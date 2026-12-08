---
title: "Payment events"
---

# Payment events

Every `transaction.*` event: the fields its `data` can carry, then each event with an example from the catalog.

<StatusRail family="transaction" />

## Shared data {#data}

| Field | Type | Note |
|---|---|---|
| `transaction_id` | uuid | The payment, as getTransaction reads it. |
| `network_id` | uuid | The network's id, as listNetworks reports it. |
| `network` | string | The network's code, such as tron. |
| `tx_hash` | string | The transaction's hash, spelled as getTransaction spells it, the way its network's explorers name it. |
| `status` | enum | The payment's status as the event leaves it, as getTransaction reports it then. One of `pending`, `confirmed`, `reverted`. |
| `credits` | object[] | The customers the payment paid: one row per customer address that received money from outside the install and asset, sorted by wallet_id, then asset_id. A transaction sent by one of the install's own addresses pays no customer: a sweep, a gas top-up, or a payout from the treasury. A Bitcoin transaction names no sender, so one that spends from any of the install's own addresses pays none. One anyone else sends pays no customer in an asset it takes, on balance, from one of the install's own addresses, such as a token issuer's transfer out of the treasury. A repeated transaction.confirmed lists every credit again, so set each credit and never add to it; it lists none once the install no longer counts any. transaction.reverted restates every credit the confirmations it takes back named, and transaction.detected the credits its confirmation would set, none of them credited before that. Each row adds about 200 bytes to the event with a 36-character external_id, and up to about 1.7 KB with one of 255 characters; only the chain limits how many one payment pays, so accept bodies as large as your largest payment's event. |
| `credits[].wallet_id` | uuid | The customer address, as getWallet reads it. |
| `credits[].external_id` | string | Your reference for the customer, as you sent it to createWallet. |
| `credits[].asset_id` | uuid | The asset's id, as listAssets reports it. |
| `credits[].asset` | string | The asset's code, such as usdt. Two assets of one network can share a code; asset_id names the one. |
| `credits[].amount` | string | What the customer was paid at this address in this asset, a decimal string above zero, network fee excluded. |
| `block_hash` | string | The block that holds the payment; in transaction.reverted, the block the reorganisation removed it from. |
| `confirmations` | object or null | How far the payment was from its network's confirmation policy when it was detected, as getTransaction reports it. Only transaction.detected carries it, null in the others, and it is not repeated as the count grows: read getTransaction for the current figure. |
| `confirmations.current` | integer or null | The blocks that hold the payment or follow its block. |
| `confirmations.required` | integer or null | The count the payment's policy asks for. |
| `generation` | integer | Counts the payment's moves into confirmed or reverted. A repeated confirmation keeps its generation, so order events by generation and then occurred_at. transaction.detected carries the generation its payment's next transaction.confirmed or transaction.reverted will, and comes before it. |

## transaction.detected {#transaction.detected}

A transaction paying one of your customer addresses is on chain and waits for its network's confirmation policy. Nothing is credited, so never credit, ship or release anything on this event; only transaction.confirmed is money in. When it is the newest event of the payment you have, set each of the payment's credits to 0 and show its credits as pending, since a newer generation means every earlier credit was taken back. It is sent for a payment of any amount, dust included; an endpoint whose events leave it out receives none. It is sent once a generation, at the install's first check of the payment, with the generation its transaction.confirmed or transaction.reverted will carry. A payment that already meets its policy at that check sends none, such as one found long after its block, and every payment on XRPL under its default policy of one confirmation, since its scanner reads only validated ledgers. Solana's scanner reads only finalized slots too, and its default policy of 8 confirmations still sends one for a payment found as it happens. Where the operator raises such a policy, each payment, already final on chain, sends one until it reaches that policy. One not yet sent to an endpoint when a later transaction.confirmed or transaction.reverted of its payment exists for that endpoint is never sent there, and its delivery ends superseded; an endpoint that does not receive the outcome gets the detection. A transaction.reverted of the same generation means the payment left the chain before it confirmed.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "6b1e0c52-3f4a-4c8e-9a17-0d2b5e8f1a28",
  "type": "transaction.detected",
  "occurred_at": "2026-09-24T09:28:01.511873Z",
  "data": {
    "transaction_id": "8d4e1f22-0c9a-4b3e-9d17-5a6b7c8d9e0f",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "network": "ethereum",
    "tx_hash": "0x4a8f1c2d3e5b6a7980c1d2e3f4a5b6c7d8e9f00112233445566778899aabbcc",
    "status": "pending",
    "credits": [
      {
        "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
        "external_id": "customer-42",
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "asset": "usdt",
        "amount": "0.015"
      }
    ],
    "block_hash": "0x000000000000000a3c2b1f0e9d8c7b6a5f4e3d2c1b0a99887766554433221100",
    "confirmations": {
      "current": 1,
      "required": 12
    },
    "generation": 1
  }
}
```

## transaction.confirmed {#transaction.confirmed}

A payment to one of your customer addresses met its network's confirmation policy; a reorganisation can still revert it. Only a payment is announced, never a payout, a sweep or a gas top-up, whose own events or listTransactions say what it did. A later change to its credits repeats it with the same generation, even to none, such as a credit that posts late or one the install no longer counts once it recognises the transaction as its own.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "6b1e0c52-3f4a-4c8e-9a17-0d2b5e8f1a13",
  "type": "transaction.confirmed",
  "occurred_at": "2026-09-24T09:31:48.204519Z",
  "data": {
    "transaction_id": "8d4e1f22-0c9a-4b3e-9d17-5a6b7c8d9e0f",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "network": "ethereum",
    "tx_hash": "0x4a8f1c2d3e5b6a7980c1d2e3f4a5b6c7d8e9f00112233445566778899aabbcc",
    "status": "confirmed",
    "credits": [
      {
        "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
        "external_id": "customer-42",
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "asset": "usdt",
        "amount": "0.015"
      }
    ],
    "block_hash": "0x000000000000000a3c2b1f0e9d8c7b6a5f4e3d2c1b0a99887766554433221100",
    "confirmations": null,
    "generation": 1
  }
}
```

## transaction.reverted {#transaction.reverted}

A reorganisation removed a payment from the chain; it can confirm again later. It is sent only for a payment whose transaction.detected or transaction.confirmed was sent. It takes back the transaction.confirmed events one generation below its own, restating every credit they named with its newest amount, and lists none when none was sent. It also ends the transaction.detected of its own generation, if one was sent; that payment left the chain before it confirmed, so clear what you showed as pending for it.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "6b1e0c52-3f4a-4c8e-9a17-0d2b5e8f1a14",
  "type": "transaction.reverted",
  "occurred_at": "2026-09-24T09:40:02.718335Z",
  "data": {
    "transaction_id": "8d4e1f22-0c9a-4b3e-9d17-5a6b7c8d9e0f",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "network": "ethereum",
    "tx_hash": "0x4a8f1c2d3e5b6a7980c1d2e3f4a5b6c7d8e9f00112233445566778899aabbcc",
    "status": "reverted",
    "credits": [
      {
        "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
        "external_id": "customer-42",
        "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
        "asset": "usdt",
        "amount": "0.015"
      }
    ],
    "block_hash": "0x000000000000000a3c2b1f0e9d8c7b6a5f4e3d2c1b0a99887766554433221100",
    "confirmations": null,
    "generation": 2
  }
}
```
