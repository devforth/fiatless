---
title: "API reference"
---

# Overview

Every operation, with the scope its key needs. The whole contract, events included, is in [openapi.yaml](/openapi.yaml).

| Operation | Request | Scope |
|---|---|---|
| [`listWallets`](/api/wallets#listWallets) | `GET /api/v1/wallets` | `ledger:read` |
| [`createWallet`](/api/wallets#createWallet) | `POST /api/v1/wallets` | `wallets:write` |
| [`getWallet`](/api/wallets#getWallet) | `GET /api/v1/wallets/{id}` | `ledger:read` |
| [`replayWebhookDelivery`](/api/webhooks#replayWebhookDelivery) | `POST /api/v1/webhook-deliveries/{id}/replay` | `webhooks:manage` |
