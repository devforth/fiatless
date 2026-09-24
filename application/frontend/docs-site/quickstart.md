# Quickstart

Give a customer an address, take a payment on it, and send a payout. Each step ends in a state you can check.

## Before you start

| Variable | Value |
|---|---|
| `$FIATLESS_URL` | The install's API origin, from its operator |
| `$FIATLESS_KEY` | An API key with `ledger:read`, `wallets:write`, `withdrawals:write` and `webhooks:manage` |
| `$WEBHOOK_URL` | An https URL on your server that answers `2xx` |

## 1. Pick a network and an asset

List the networks, then one network's active assets. Pick one whose `capabilities` allow `deposit`.

<!-- run: listNetworks 200 NETWORK_ID=data.0.id -->
```sh
curl -sS "$FIATLESS_URL/api/v1/networks" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

```json
{
  "data": [
    {
      "id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
      "chain_id": "a8e61db9-80af-541e-a966-0f61bce82a13",
      "chain_code": "ethereum",
      "name": "Ethereum",
      "symbol": "ETH",
      "network": "SEPOLIA",
      "explorer_url": "https://sepolia.etherscan.io/tx/{{tx_id}}",
      "confirmation_policy": {
        "id": "8295bd60-2dba-4a52-a48a-7cd8a7c3ed7b",
        "version": 1,
        "mode": "count",
        "required_confirmation_count": 12,
        "target_phase": null
      },
      "created_at": "2026-09-24T09:00:00Z"
    }
  ],
  "page": { "next_cursor": null, "has_more": false }
}
```

<!-- run: listAssets 200 ASSET_ID=data.0.id -->
```sh
curl -sS "$FIATLESS_URL/api/v1/assets?network_id=$NETWORK_ID&state=active" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

```json
{
  "data": [
    {
      "id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
      "coin_id": "88364724-5ad8-55af-8b20-b32f2a09c820",
      "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
      "asset_key": "native",
      "standard": "native",
      "amount_model": "atomic_integer",
      "decimals": 18,
      "onchain_identity": {},
      "name": "Ethereum",
      "symbol": "ETH",
      "logo_url": "/static/eth.svg",
      "state": "active",
      "reason_code": null,
      "capabilities": { "deposit": true, "withdraw": true, "sweep": false },
      "allowlist_revision": 1,
      "verified_position": 0,
      "verified_block_hash": null,
      "verification": {},
      "created_at": "2026-09-24T09:00:00Z"
    }
  ],
  "page": { "next_cursor": null, "has_more": false }
}
```

**Done when** you hold a `network_id` and an `asset_id`.

## 2. Register an endpoint

Register it first: an endpoint gets only events published after it exists.

<!-- run: registerWebhookEndpoint 201 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/webhook-endpoints" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  --json @- <<JSON
{"url": "$WEBHOOK_URL"}
JSON
```

`201 Created`

```json
{
  "id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
  "url": "https://example.com/fiatless/events",
  "description": null,
  "status": "active",
  "secret_version": 1,
  "disabled_reason_code": null,
  "created_at": "2026-09-24T09:00:01Z",
  "updated_at": "2026-09-24T09:00:01Z",
  "secret": "whsec_5db90cb49696125d60fd885faa26d4213bcb98c3d59c17733f0c435e05314cdf"
}
```

The same URL again answers `200` with the same `secret`. Until the operator sets a signing key, the call answers `503` with `webhooks_unavailable`.

::: danger
Anyone who holds the `secret` can sign events your server will trust. Keep it out of logs and source code.
:::

**Done when** the `secret` is stored on your server.

## 3. Create a customer address

Send the customer's reference as `external_id`, with the assets to accept.

<!-- run: createWallet 202 WALLET_ID=id -->
```sh
curl -sS "$FIATLESS_URL/api/v1/wallets" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  -H "Idempotency-Key: signup-8842" \
  --json @- <<JSON
{"network_id": "$NETWORK_ID", "external_id": "8842", "asset_ids": ["$ASSET_ID"]}
JSON
```

`202 Accepted · Location: /api/v1/wallets/{id}`

```json
{
  "id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
  "external_id": "8842",
  "address_type": "evm_hex",
  "address": null,
  "routing_tag": null,
  "status": "queued",
  "history_sync": { "status": "pending", "completed_at": null, "failure": null },
  "asset_ids": ["311d52dc-f56b-40b3-b77d-b68fab806e29"],
  "failure": null,
  "created_at": "2026-09-24T09:00:02Z",
  "updated_at": "2026-09-24T09:00:02Z"
}
```

<StatusRail family="wallet" current="queued" />

Wait for `wallet.activated`, then read the address with `getWallet`. The event carries no address.

<!-- run: getWallet 200 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/wallets/$WALLET_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

```json
{
  "id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "external_id": "8842",
  "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
  "address": "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359",
  "address_type": "evm_hex",
  "routing_tag": null,
  "status": "active",
  "history_sync": { "status": "pending", "completed_at": null, "failure": null },
  "asset_ids": ["311d52dc-f56b-40b3-b77d-b68fab806e29"],
  "failure": null,
  "created_at": "2026-09-24T09:00:02Z",
  "updated_at": "2026-09-24T09:00:04Z"
}
```

::: warning
Only assets in `asset_ids` are credited. Anything else sent to the address is not.
:::

**Done when** `getWallet` shows `status: "active"` and an `address`.

## 4. Receive a payment

A payment needs a chain, so this step has no call. Once one confirms, your endpoint receives `transaction.confirmed`:

<<< @/.generated/events/transaction.confirmed.json

[Verify the signature](/webhooks/signatures), store the event once by its `id`, then answer `2xx`. Record the payment, and reverse it if `transaction.reverted` follows.

::: warning
The event names no customer: it carries no `wallet_id` or `external_id`. Its `amounts` are the change to the whole install's funds.
:::

**Done when** the event is stored once and answered with `2xx`.

## 5. Check the balance

The balance is per asset for the whole install, and reads `"0"` until a payment confirms.

<!-- run: listBalances 200 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/balances?network_id=$NETWORK_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

```json
{
  "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
  "balances": [
    {
      "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
      "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
      "confirmed": "0",
      "held": "0",
      "available": "0",
      "spendable": false
    }
  ]
}
```

**Done when** `available` covers the payout and its network fee, and `spendable` is `true`.

## 6. Send a payout

Payouts leave from the treasury, and an EVM `address` must carry its checksum.

<!-- run: createWithdrawal 202 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/withdrawals" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  -H "Idempotency-Key: payout-8842-1" \
  --json @- <<JSON
{"source": "treasury", "asset_id": "$ASSET_ID", "amount": "0.01",
 "destination": {"address": "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"},
 "fee_policy": "normal"}
JSON
```

`202 Accepted · Location: /api/v1/withdrawals/{id}`

```json
{
  "id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
  "asset_id": "311d52dc-f56b-40b3-b77d-b68fab806e29",
  "source": "treasury",
  "amount": "0.01",
  "destination": {
    "address": "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed",
    "type": "address",
    "tag": null,
    "memo": null
  },
  "fee_policy": "normal",
  "status": "queued",
  "last_settled_status": "queued",
  "chain_transaction_id": null,
  "tx_hash": null,
  "failure": null,
  "transaction": null,
  "completed_at": null,
  "created_at": "2026-09-24T09:00:05Z",
  "updated_at": "2026-09-24T09:00:05Z"
}
```

<StatusRail family="withdrawal" current="queued" />

::: danger
A payout cannot be cancelled. Check the `destination` before you send.
:::

**Done when** `withdrawal.confirmed` arrives, or `getWithdrawal` shows `status: "confirmed"`.
