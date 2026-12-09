---
title: "API reference"
---

# Overview

Every operation, with the scope its key needs. The whole contract, events included, is in [openapi.yaml](../openapi.yaml).

| Operation | Request | Scope |
|---|---|---|
| [`listWallets`](wallets.md#listwallets) | `GET /api/v1/wallets` | `ledger:read` |
| [`createWallet`](wallets.md#createwallet) | `POST /api/v1/wallets` | `wallets:write` |
| [`getWallet`](wallets.md#getwallet) | `GET /api/v1/wallets/{id}` | `ledger:read` |
| [`replayWebhookDelivery`](webhooks.md#replaywebhookdelivery) | `POST /api/v1/webhook-deliveries/{id}/replay` | `webhooks:manage` |
