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

<p class="fl-caption">200 OK</p>

```json
{
  "data": [
    {
      "id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "chain_id": "d45fbab3-3b7d-5afb-b3eb-0f72abe72a43",
      "chain_code": "bitcoin",
      "name": "Bitcoin",
      "symbol": "BTC",
      "network": "SIGNET",
      "explorer_url": "https://mempool.space/signet/tx/{{tx_id}}",
      "confirmation_policy": {
        "id": "41109761-6f10-5cba-9035-ac1efd4a1f6d",
        "version": 1,
        "mode": "count",
        "required_confirmation_count": 6,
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

<p class="fl-caption">200 OK</p>

```json
{
  "data": [
    {
      "id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
      "coin_id": "d98a87b3-39c5-5d08-9340-032cc013bd6f",
      "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "asset_key": "native",
      "standard": "native",
      "amount_model": "atomic_integer",
      "decimals": 8,
      "onchain_identity": { "kind": "native" },
      "name": "Bitcoin",
      "symbol": "BTC",
      "logo_url": "/static/btc.svg",
      "state": "active",
      "reason_code": null,
      "capabilities": { "deposit": true, "withdraw": true, "sweep": false },
      "allowlist_revision": 1,
      "verified_position": 0,
      "verified_block_hash": null,
      "verification": { "source": "provisioning:bitcoin" },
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

<p class="fl-caption">201 Created</p>

```json
{
  "id": "0b6f3a52-7c1d-4a8e-9f10-2d3c4b5a6e7f",
  "url": "https://example.com/fiatless/events",
  "description": null,
  "status": "active",
  "secret_version": 1,
  "disabled_reason_code": null,
  "transaction_detected": true,
  "created_at": "2026-09-24T09:00:01Z",
  "updated_at": "2026-09-24T09:00:01Z",
  "secret": "whsec_…"
}
```

The same URL again answers `200` with the same endpoint and no `secret`: if you lose the secret, [rotate it](/webhooks/signatures#rotate-the-secret). Until the operator sets a signing key, the call answers `503` with `webhooks_unavailable`.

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

<p class="fl-caption">202 Accepted · Location: /api/v1/wallets/{id}</p>

```json
{
  "id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "external_id": "8842",
  "address_type": "p2tr",
  "address": null,
  "routing_tag": null,
  "status": "queued",
  "history_sync": { "status": "pending", "completed_at": null, "failure": null },
  "asset_ids": ["88ff7129-30fb-5f41-ae6b-f6d93eea1bc9"],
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

<p class="fl-caption">200 OK</p>

```json
{
  "id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "external_id": "8842",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "address": "tb1p4qhjn9zdvkux4e44uhx8tc55attvtyu358kutcqkudyccelu0wasjpkd5c",
  "address_type": "p2tr",
  "routing_tag": null,
  "status": "active",
  "history_sync": { "status": "pending", "completed_at": null, "failure": null },
  "asset_ids": ["88ff7129-30fb-5f41-ae6b-f6d93eea1bc9"],
  "failure": null,
  "created_at": "2026-09-24T09:00:02Z",
  "updated_at": "2026-09-24T09:00:04Z"
}
```

::: warning
Only assets in `asset_ids` are credited automatically. Another active asset sent to the address waits for the operator: see [Customer addresses](/customer-addresses).
:::

**Done when** `getWallet` shows `status: "active"` and an `address`.

## 4. Receive a payment

A payment needs a chain, so this step has no call. Once one confirms, your endpoint receives `transaction.confirmed`:

<<< @/.generated/events/transaction.confirmed.json

[Verify the signature](/webhooks/signatures), store the event once by its `id`, then answer `2xx`. Each entry in `wallets` is a customer the payment paid, named by your `external_id`: set that customer's credit for this transaction and asset to the entry's amount. A later `transaction.reverted` sets those credits back to 0. Skip an event not newer than the last you applied for the transaction, by `canonicality_generation` and then `occurred_at`. A `transaction.detected` only says the payment is on its way: set its credits to 0 and show it as pending. [Payments](/payments#credit-a-customer) has the whole rule.

**Done when** the event is stored once, its customer is credited, and it is answered with `2xx`.

## 5. Check the balance

The balance is per asset, for the whole install.

<!-- run: listBalances 200 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/balances?network_id=$NETWORK_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-caption">200 OK</p>

```json
{
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "balances": [
    {
      "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
      "confirmed": "0.5",
      "held": "0",
      "available": "0.5",
      "spendable": true
    }
  ]
}
```

**Done when** `available` covers the payout and its network fee, and `spendable` is `true`.

## 6. Send a payout

Payouts leave from the treasury. A payout the treasury cannot fund yet waits in `queued`: see [When money is short](/payouts#when-money-is-short).

<!-- run: createWithdrawal 202 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/withdrawals" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  -H "Idempotency-Key: payout-8842-1" \
  --json @- <<JSON
{"source": "treasury", "asset_id": "$ASSET_ID", "amount": "0.1",
 "destination": {"address": "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"},
 "fee_policy": "normal", "external_id": "payout-8842"}
JSON
```

<p class="fl-caption">202 Accepted · Location: /api/v1/withdrawals/{id}</p>

```json
{
  "id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
  "source": "treasury",
  "amount": "0.1",
  "destination": {
    "address": "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx",
    "type": "address",
    "tag": null,
    "memo": null
  },
  "fee_policy": "normal",
  "external_id": "payout-8842",
  "status": "queued",
  "waiting_reason": null,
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

Retry with the same `external_id`: a repeat answers with this payout, however late, and never queues a second one.

**Done when** `withdrawal.confirmed` arrives, or `getWithdrawal` shows `status: "confirmed"`.
