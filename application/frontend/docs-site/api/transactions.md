---
title: "Transactions"
---

# Transactions

## List transactions {#listtransactions}

`listTransactions` · `GET /api/v1/transactions` · scope `ledger:read`

Returns your install's transactions on chain, the most recently
recorded first (`created_at`): payments, payouts and sweeps.
Transactions found by history sync and by the live scanner form one
list, so a history read records older transactions after newer ones;
`block_number` gives their order on chain. Confirmation progress
matches `getTransaction`.

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `cursor` | string | Optional. The previous page's `next_cursor`, passed back as received. Send the same filters with it; `limit` may change between pages. A cursor never expires. A malformed one answers `400` with `invalid_request`. |
| `limit` | integer | Optional. The most rows to return. Default `50`. |
| `wallet_id` | uuid | Optional. An unknown one answers `400` with `error.field`. |
| `external_id` | string | Optional. Your reference for a customer, as you sent it to `createWallet`: the transactions of its addresses, on every network unless `network` names one. One that names no address lists none. |
| `network` | string | Optional. A network's `code`, in any case, or its `id`, from `listNetworks`. A code names the network this install runs for it, so the same code works on a testnet install and a mainnet one. One that names no network of this install answers `400` with `error.field`. |
| `asset` | string | Optional. An asset's `id`, or its `code` in any case, read within `network` when the request names one. A code that names no asset, or more than one (USDT on two networks, a token and its bridged copy), answers `400` with `error.field`, the candidates' ids in its message. |
| `type` | enum | Optional. A type the transaction has, as `types` lists it. `payment` lists the payments `transaction.*` events announce. One of `payment`, `payout`, `sweep`. |
| `status` | enum | Optional. `pending` until the transaction meets its network's confirmation policy, as `confirmations` counts; `confirmed` once it does; `reverted` once a reorganisation removed it, until it is on chain again, when it is `pending` again. One of `pending`, `confirmed`, `reverted`. |
| `tx_hash` | string | Optional. The hash as `tx_hash` spells it, which is how its network's nodes and explorers name it. |
| `created_from` | date-time | Optional. Inclusive RFC 3339 lower time boundary. |
| `created_to` | date-time | Optional. Exclusive RFC 3339 upper time boundary. |

```sh
curl -sS "$FIATLESS_URL/api/v1/transactions" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | One page of transactions, the most recently recorded first. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | The read took more than 15 seconds and was stopped; ask again with a narrower filter or a smaller `limit`. The code is `service_unavailable`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `data` | [Transaction](transactions.md#gettransaction)[] |  |
| `next_cursor` | string or null | Pass it back as `cursor` for the next page; null on the last page. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "data": [
    {
      "id": "8d4e1f22-0c9a-4b3e-9d17-5a6b7c8d9e0f",
      "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "network": "bitcoin",
      "tx_hash": "d932b0bcbe737d901dc9d7404d49ab14ac8c7162f58a3ab8726736438153dc09",
      "amounts": [
        {
          "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
          "asset": "btc",
          "amount": "0.25",
          "usd_rate": "97015.2"
        }
      ],
      "credits": [
        {
          "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
          "external_id": "8842",
          "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
          "asset": "btc",
          "amount": "0.25",
          "usd_rate": "97015.2"
        }
      ],
      "types": [
        "payment"
      ],
      "status": "confirmed",
      "block_number": 95,
      "block_hash": "00000000f490b2bf600ed222d5f4b88258da932dccd7c815afbcdef302ea2310",
      "confirmations": {
        "current": 6,
        "required": 6
      },
      "fee": null,
      "sender_address": null,
      "confirmed_at": "2026-12-09T07:06:51.951402Z",
      "reverted_at": null,
      "created_at": "2026-12-09T06:06:51.951402Z",
      "updated_at": "2026-12-09T07:06:51.951402Z"
    }
  ],
  "next_cursor": null
}
```

## Get transaction {#gettransaction}

`getTransaction` · `GET /api/v1/transactions/{id}` · scope `ledger:read`

Returns one transaction, in the same shape as `listTransactions`.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/transactions/$TRANSACTION_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The transaction as it is now. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | The read took more than 15 seconds and was stopped; ask again with a narrower filter or a smaller `limit`. The code is `service_unavailable`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `network_id` | uuid |  |
| `network` | string | The network's `code`, such as `tron`. |
| `tx_hash` | string | The transaction's hash as its network's nodes and explorers name it: `0x` and 64 lowercase hex characters on an EVM network, 64 lowercase hex characters on Tron and Bitcoin, 64 uppercase hex characters on XRPL, and the first signature in base58 on Solana. |
| `amounts` | object[] | What this transaction moved for your install, one signed row per asset, sorted by `asset_id`. It covers your customer addresses, plus the treasury's side of a sweep or payout, or of a move from a customer address into the treasury that your install did not make, by the same rule as the ledger behind `listBalances`. A payment shows its amount from detection on. The network fee is not included (see `fee`), except on Bitcoin, where a sweep's amounts include the fee its inputs paid. A reverted transaction, or a failed payout whose amount was released, adds nothing, and a payout whose transaction failed or moved none of its asset adds nothing, at the latest from the moment its transaction confirms. Empty when nothing your install owns moved. |
| `amounts[].asset_id` | uuid | The asset, within the transaction's `network_id`. |
| `amounts[].asset` | string | The asset's `code`, such as `usdt`; two assets of one network can share it. |
| `amounts[].amount` | string | The signed change to your install's funds in this asset: positive credits the install, negative debits it. A payment reads positive, a payout negative. A move between your own addresses, such as a sweep into the treasury, nets out. On an account-model chain it reads `0`; on a UTXO chain it reads minus the miner fee. A network fee recorded on its own is not in `amount`; it is `fee`. Summed over a page, `amount` moves `confirmed` by the same total, less the fees your install paid. `fee` does not say who paid it. |
| `amounts[].usd_rate` | string or null | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `credits` | object[] | The customers this transaction paid: one row per customer address that received money from outside your install and asset, sorted by `wallet_id`, then `asset_id`. A transaction sent by one of your own addresses pays no customer, even where it credits a customer address: a sweep, a gas top-up, or a payout from your treasury. A Bitcoin transaction names no sender, so one that spends from any of your own addresses pays no customer. A transaction anyone else sends pays no customer in an asset it takes, on balance, from one of your own addresses, such as a token issuer's transfer out of your treasury. Empty when the transaction paid no customer, and once it is reverted. |
| `credits[].wallet_id` | uuid | The customer address, as `getWallet` reads it. |
| `credits[].external_id` | string | Your reference for the customer, as you sent it to `createWallet`. |
| `credits[].asset_id` | uuid | The asset, within the transaction's `network_id`. |
| `credits[].asset` | string | The asset's `code`, such as `usdt`; two assets of one network can share it. |
| `credits[].amount` | string | What this address received in this asset, always above zero; the network fee is not included. |
| `credits[].usd_rate` | string or null | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `types` | enum[] | What the transaction is to your install, in the order payment, payout, sweep. Empty for any other transaction at your addresses, such as a token issuer's transfer out of one. One of `payment`, `payout`, `sweep`. |
| `status` | enum | `pending` until the transaction meets its network's confirmation policy, as `confirmations` counts; `confirmed` once it does; `reverted` once a reorganisation removed it, until it is on chain again, when it is `pending` again. One of `pending`, `confirmed`, `reverted`. |
| `block_number` | integer or null | The block that holds the transaction: the block height, the slot on Solana, the ledger index on XRPL. Null while none is known. |
| `block_hash` | string or null | The hash of that block or ledger, spelled as its network's nodes name it (base58 on Solana); null while none is known. |
| `confirmations` | object |  |
| `confirmations.current` | integer or null | The blocks that hold the transaction or follow its block, as last counted; null before the first count. |
| `confirmations.required` | integer or null | The count the transaction's confirmation policy asks for. |
| `fee` | string or null | The transaction's network fee, in the network's native asset; null when the install could read none. |
| `sender_address` | string or null | The address that sent the transaction, where the chain names one; null on Bitcoin. |
| `confirmed_at` | date-time or null |  |
| `reverted_at` | date-time or null |  |
| `created_at` | date-time |  |
| `updated_at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "id": "8d4e1f22-0c9a-4b3e-9d17-5a6b7c8d9e0f",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "network": "bitcoin",
  "tx_hash": "d932b0bcbe737d901dc9d7404d49ab14ac8c7162f58a3ab8726736438153dc09",
  "amounts": [
    {
      "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
      "asset": "btc",
      "amount": "0.25",
      "usd_rate": "97015.2"
    }
  ],
  "credits": [
    {
      "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
      "external_id": "8842",
      "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
      "asset": "btc",
      "amount": "0.25",
      "usd_rate": "97015.2"
    }
  ],
  "types": [
    "payment"
  ],
  "status": "confirmed",
  "block_number": 95,
  "block_hash": "00000000f490b2bf600ed222d5f4b88258da932dccd7c815afbcdef302ea2310",
  "confirmations": {
    "current": 6,
    "required": 6
  },
  "fee": null,
  "sender_address": null,
  "confirmed_at": "2026-12-09T07:06:51.951402Z",
  "reverted_at": null,
  "created_at": "2026-12-09T06:06:51.951402Z",
  "updated_at": "2026-12-09T07:06:51.951402Z"
}
```
