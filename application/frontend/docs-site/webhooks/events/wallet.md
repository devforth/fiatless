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
  "id": "b14642c6-1c13-5318-bcb6-aba0e3c751b2",
  "type": "wallet.deposit_credited",
  "occurred_at": "2026-12-09T07:41:52.554209Z",
  "data": {
    "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
    "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
    "network": "bitcoin",
    "external_id": "8842",
    "credit_id": "4f0b8d2e-6a71-4c95-8e3d-1b2a9c7f5e60",
    "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
    "asset": "btc",
    "amount": "0.0005",
    "tx_hash": "5326e34a58df1073c0c74f7abdce2f8ff21201559b2688b0fae0b390bf856a3e"
  }
}
```

## wallet.deposit_credit_reversed {#wallet.deposit_credit_reversed}

An operator credit was taken back; subtract it from the customer once per credit_id, which is the credit's. With reason superseded_by_chain_effect the payment transaction_id names was recorded after the credit, and its transaction.confirmed stays the deposit; with operator_reversal the operator reversed a credit the ledger counted twice.

<p class="fl-caption">Example · from the catalog</p>

```json
{
  "id": "a50fcddc-28e9-5308-bbb5-7565cf92ab22",
  "type": "wallet.deposit_credit_reversed",
  "occurred_at": "2026-12-09T09:41:06.218437Z",
  "data": {
    "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
    "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
    "network": "bitcoin",
    "external_id": "8842",
    "credit_id": "4f0b8d2e-6a71-4c95-8e3d-1b2a9c7f5e60",
    "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
    "asset": "btc",
    "amount": "0.0005",
    "tx_hash": "5326e34a58df1073c0c74f7abdce2f8ff21201559b2688b0fae0b390bf856a3e",
    "reason": "superseded_by_chain_effect",
    "transaction_id": "46bb426e-d48f-5716-acaf-b080f21490f3"
  }
}
```
