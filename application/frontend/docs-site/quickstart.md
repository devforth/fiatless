# Quickstart

Give a customer an address, take a payment on it, and send a payout. Each step ends in a state you can check.

## Before you start

| Variable | Value |
|---|---|
| `$FIATLESS_URL` | The install's API origin, from its operator, or from [your own install](./operate/index.md#quick-start) |
| `$FIATLESS_KEY` | An API key with `ledger:read`, `wallets:write`, `payouts:write` and `webhooks:manage` |
| `$WEBHOOK_URL` | An https URL on your server that answers `2xx`; plain http works too, with events sent in clear text |

Step 6 needs payouts on for the network's chain family, a switch the install's operator turns on
([The switches](./operate/run/money-lanes.md#switches)); an install started with no settings has them off.

### On a machine others use

The commands below put the key on curl's command line, where other accounts of the machine see it in the process list
while a call runs. There, export the key and have curl 8.3 or later read it by name, as the
[operator reference](./operate/reference/http.md) does:

```sh
curl -sS "$FIATLESS_URL/api/v1/networks" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

## 1. Pick a network and an asset

List the networks, then one network's assets. Pick one whose `capabilities` allow `deposit` and `payout`. A request names a network by its `code`, which stays the same when you move from a testnet install to a mainnet one.

<!-- run: listNetworks 200 NETWORK=data.0.code -->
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
      "code": "bitcoin",
      "family": "bitcoin",
      "name": "Bitcoin Signet",
      "native_symbol": "BTC",
      "testnet": true,
      "explorer_tx_url": "https://mempool.space/signet/tx/{tx_hash}",
      "confirmations": { "required": 6 },
      "address_type": "p2tr"
    }
  ],
  "next_cursor": null
}
```

<!-- run: listAssets 200 ASSET_ID=data.0.id -->
```sh
curl -sS "$FIATLESS_URL/api/v1/assets?network=$NETWORK" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-caption">200 OK</p>

```json
{
  "data": [
    {
      "id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
      "code": "btc",
      "network": "bitcoin",
      "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "standard": "native",
      "decimals": 8,
      "onchain_identity": null,
      "name": "Bitcoin",
      "symbol": "BTC",
      "logo_url": "/static/btc.svg",
      "capabilities": { "deposit": true, "payout": true }
    }
  ],
  "next_cursor": null
}
```

**Done when** you hold the network's `code` and the asset's `id`.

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
  "events": null,
  "created_at": "2026-09-24T09:00:01Z",
  "updated_at": "2026-09-24T09:00:01Z",
  "secret": "whsec_…"
}
```

`events` `null` is every event type; send a list in `events` to take only some. The same URL again answers `200` with the same endpoint and no `secret`: if you lose the secret, [rotate it](./webhooks/signatures.md#rotate-the-secret). The secret is in the form [Standard Webhooks](./webhooks/signatures.md) defines, so its libraries verify each event with it as it is.

::: danger
Anyone who holds the `secret` can sign events your server will trust. Keep it out of logs and source code.
:::

**Done when** the `secret` is stored on your server. To check your handler now, call `sendWebhookTestEvent`: it sends one signed `endpoint.test` event.

## 3. Create a customer address

Send the customer's reference as `external_id`. The answer holds the address and, in `assets`, the codes it accepts: every active asset of the network.

<!-- run: createWallet 201 WALLET_ID=id -->
```sh
curl -sS "$FIATLESS_URL/api/v1/wallets" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  --json @- <<JSON
{"network": "$NETWORK", "external_id": "8842"}
JSON
```

<p class="fl-caption">201 Created · Location: /api/v1/wallets/{id}</p>

```json
{
  "id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "external_id": "8842",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "network": "bitcoin",
  "address": "tb1p4qhjn9zdvkux4e44uhx8tc55attvtyu358kutcqkudyccelu0wasjpkd5c",
  "assets": ["btc"],
  "created_at": "2026-09-24T09:00:02Z"
}
```

Read it again at any time with `getWallet`.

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
  "network": "bitcoin",
  "address": "tb1p4qhjn9zdvkux4e44uhx8tc55attvtyu358kutcqkudyccelu0wasjpkd5c",
  "assets": ["btc"],
  "created_at": "2026-09-24T09:00:02Z"
}
```

::: warning
Every asset in the address's `assets` is credited. Anything else sent to the address is not: see [Customer addresses](./customer-addresses.md).
:::

**Done when** the customer's `address` is stored on your server.

## 4. Receive a payment

A payment needs a chain, so this step has no call. Once one confirms, your endpoint receives `transaction.confirmed`:

<<< @/.generated/events/transaction.confirmed.json

[Verify the signature](./webhooks/signatures.md), store the event once by its `id`, then answer `2xx`. Each row in `credits` is what the payment paid a customer in one asset, named by your `external_id`: set that customer's credit for this transaction and asset to the row's `amount`. A later `transaction.reverted` sets those credits back to 0. Skip an event not newer than the last you applied for the transaction, by `generation` and then `occurred_at`. A `transaction.detected` only says the payment is on its way: set its credits to 0 and show it as pending. [Payments](./payments.md#credit-a-customer) has the whole rule.

If your install holds payments, a row can carry a `held_payment_id`: do not credit it until you release it ([Held payments](./held-payments.md)).

**Done when** the event is stored once, its customer is credited, and it is answered with `2xx`.

## 5. Check the balance

The balance is per asset, for the whole install.

<!-- run: listBalances 200 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/balances?network=$NETWORK" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-caption">200 OK</p>

```json
{
  "data": [
    {
      "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "network": "bitcoin",
      "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
      "asset": "btc",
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

Payouts leave from the treasury. Name the network and the asset by their codes, as for an address. A payout the treasury cannot fund yet waits in `queued`: see [When money is short](./payouts.md#when-money-is-short). An asset whose `capabilities` do not allow `payout`, as while its family's payout switch is off, answers `422` with `asset_unavailable`.

<!-- run: createPayout 202 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/payouts" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  --json @- <<JSON
{"network": "$NETWORK", "asset": "btc", "amount": "0.1",
 "destination": {"address": "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"},
 "external_id": "payout-8842"}
JSON
```

<p class="fl-caption">202 Accepted · Location: /api/v1/payouts/{id}</p>

```json
{
  "id": "c17401b0-2256-438c-b9fd-4b860c9216a7",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "network": "bitcoin",
  "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
  "asset": "btc",
  "amount": "0.1",
  "destination": {
    "address": "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx",
    "tag": null
  },
  "fee_policy": null,
  "external_id": "payout-8842",
  "status": "queued",
  "approval_reason": null,
  "waiting_reason": null,
  "tx_hash": null,
  "failure": null,
  "transaction": null,
  "completed_at": null,
  "created_at": "2026-09-24T09:00:05Z",
  "updated_at": "2026-09-24T09:00:05Z"
}
```

<StatusRail family="payout" current="queued" />

A payout the install holds for approval answers `"status": "needs_approval"` instead, with `approval_reason`; it goes on once the operator approves it. See [Payouts](./payouts.md).

::: danger
A payout cannot be cancelled. Check the `destination` before you send.
:::

Retry with the same `external_id`: a repeat answers with this payout as it is now, however late, and never queues a second one.

**Done when** `payout.confirmed` arrives, or `getPayout` shows `status: "confirmed"`.
