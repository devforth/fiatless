---
title: "API reference"
---

# Overview

Every operation, with the scope its key needs. The whole contract, events included, is in [openapi.yaml](../openapi.yaml).

| Operation | Request | Scope |
|---|---|---|
| [`listNetworks`](catalog.md#listnetworks) | `GET /api/v1/networks` | `ledger:read` |
| [`listAssets`](catalog.md#listassets) | `GET /api/v1/assets` | `ledger:read` |
| [`listRates`](catalog.md#listrates) | `GET /api/v1/rates` | `ledger:read` |
| [`listCoins`](catalog.md#listcoins) | `GET /api/v1/coins` | `ledger:read` |
| [`listWallets`](wallets.md#listwallets) | `GET /api/v1/wallets` | `ledger:read` |
| [`createWallet`](wallets.md#createwallet) | `POST /api/v1/wallets` | `wallets:write` |
| [`getWallet`](wallets.md#getwallet) | `GET /api/v1/wallets/{id}` | `ledger:read` |
| [`listBalances`](balances.md#listbalances) | `GET /api/v1/balances` | `ledger:read` |
| [`listTransactions`](transactions.md#listtransactions) | `GET /api/v1/transactions` | `ledger:read` |
| [`getTransaction`](transactions.md#gettransaction) | `GET /api/v1/transactions/{id}` | `ledger:read` |
| [`listPayouts`](payouts.md#listpayouts) | `GET /api/v1/payouts` | `ledger:read` |
| [`createPayout`](payouts.md#createpayout) | `POST /api/v1/payouts` | `payouts:write` |
| [`getPayout`](payouts.md#getpayout) | `GET /api/v1/payouts/{id}` | `ledger:read` |
| [`listWebhookEndpoints`](webhooks.md#listwebhookendpoints) | `GET /api/v1/webhook-endpoints` | `webhooks:manage` |
| [`registerWebhookEndpoint`](webhooks.md#registerwebhookendpoint) | `POST /api/v1/webhook-endpoints` | `webhooks:manage` |
| [`updateWebhookEndpoint`](webhooks.md#updatewebhookendpoint) | `POST /api/v1/webhook-endpoints/{id}` | `webhooks:manage` |
| [`disableWebhookEndpoint`](webhooks.md#disablewebhookendpoint) | `POST /api/v1/webhook-endpoints/{id}/disable` | `webhooks:manage` |
| [`rotateWebhookEndpointSecret`](webhooks.md#rotatewebhookendpointsecret) | `POST /api/v1/webhook-endpoints/{id}/rotate-secret` | `webhooks:manage` |
| [`sendWebhookTestEvent`](webhooks.md#sendwebhooktestevent) | `POST /api/v1/webhook-endpoints/{id}/test` | `webhooks:manage` |
| [`listWebhookDeliveries`](webhooks.md#listwebhookdeliveries) | `GET /api/v1/webhook-deliveries` | `webhooks:manage` |
| [`getWebhookDelivery`](webhooks.md#getwebhookdelivery) | `GET /api/v1/webhook-deliveries/{id}` | `webhooks:manage` |
| [`replayWebhookDelivery`](webhooks.md#replaywebhookdelivery) | `POST /api/v1/webhook-deliveries/{id}/replay` | `webhooks:manage` |
| [`getKey`](keys.md#getkey) | `GET /api/v1/key` | any key |
