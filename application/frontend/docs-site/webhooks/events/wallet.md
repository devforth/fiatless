---
title: "Wallet events"
---

# Wallet events

Every `wallet.*` event: the fields its `data` can carry, then each event with an example from the catalog.

## Shared data {#data}

| Field | Type | Note |
|---|---|---|
| `wallet_id` | uuid | The customer address, as getWallet reads it. |
| `network_id` | uuid | The network's id, as listNetworks reports it. |
| `network` | string | The network's code, such as tron. |
| `external_id` | string | Your reference for the customer, as you sent it to createWallet. |
| `credit_id` | uuid | The operator's credit, the same in both events: add each credit_id once on wallet.deposit_credited, and take it back once on wallet.deposit_credit_reversed. |
| `asset_id` | uuid | The asset's id, as listAssets reports it. |
| `asset` | string | The asset's code, such as usdt. Two assets of one network can share a code; asset_id names the one. |
| `amount` | string | What the operator credited to the customer, a decimal string in the asset's own units, above zero. |
| `tx_hash` | string or null | The transaction the money came in, when the operator found it; otherwise null. |
| `reason` | enum | Optional. Only in wallet.deposit_credit_reversed: superseded_by_chain_effect when the payment transaction_id names was recorded after the credit, operator_reversal when the operator reversed it. One of `superseded_by_chain_effect`, `operator_reversal`. |
| `transaction_id` | uuid or null | Optional. Only in wallet.deposit_credit_reversed: the payment that repeated the credit, as getTransaction reads it, or null for operator_reversal. |

## wallet.deposit_credited {#wallet.deposit_credited}

An operator credited money the address holds on chain that no payment event reported; add it to the customer once per credit_id. A later wallet.deposit_credit_reversed with the same credit_id takes it back.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "6b1e0c52-3f4a-4c8e-9a17-0d2b5e8f1a15",
  "type": "wallet.deposit_credited",
  "occurred_at": "2026-10-06T08:14:52.031447Z",
  "data": {
    "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "network": "ethereum",
    "external_id": "customer-42",
    "credit_id": "4f0b8d2e-6a71-4c95-8e3d-1b2a9c7f5e60",
    "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
    "asset": "usdt",
    "amount": "0.25",
    "tx_hash": "0x9c1d2e3f4a5b6c7d8e9f00112233445566778899aabbccddeeff001122334455"
  }
}
```

## wallet.deposit_credit_reversed {#wallet.deposit_credit_reversed}

An operator credit was taken back; subtract it from the customer once per credit_id, which is the credit's. With reason superseded_by_chain_effect the payment transaction_id names was recorded after the credit, and its transaction.confirmed stays the deposit; with operator_reversal the operator reversed a credit the ledger counted twice.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "0d4c2b7a-8e1f-4a39-b6c5-2f7e9a1d3c48",
  "type": "wallet.deposit_credit_reversed",
  "occurred_at": "2026-10-06T09:02:17.553201Z",
  "data": {
    "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
    "network_id": "7845483d-e3b5-4754-bcec-cc6c2019ad89",
    "network": "ethereum",
    "external_id": "customer-42",
    "credit_id": "4f0b8d2e-6a71-4c95-8e3d-1b2a9c7f5e60",
    "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
    "asset": "usdt",
    "amount": "0.25",
    "tx_hash": "0x9c1d2e3f4a5b6c7d8e9f00112233445566778899aabbccddeeff001122334455",
    "reason": "superseded_by_chain_effect",
    "transaction_id": "8d4e1f22-0c9a-4b3e-9d17-5a6b7c8d9e0f"
  }
}
```
