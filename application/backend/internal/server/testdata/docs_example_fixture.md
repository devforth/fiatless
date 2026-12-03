# Runner fixture

The quickstart's calls, run against a funded signet install. Ids and times match by format.

<!-- run: listNetworks 200 NETWORK_ID=data.0.id -->
```sh
curl -sS "$FIATLESS_URL/api/v1/networks" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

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
      "confirmations": {
        "required": 6
      },
      "address_type": "p2tr"
    }
  ],
  "next_cursor": null
}
```

<!-- run: listAssets 200 ASSET_ID=data.0.id -->
```sh
curl -sS "$FIATLESS_URL/api/v1/assets?network=$NETWORK_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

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
      "capabilities": {
        "deposit": true,
        "payout": true
      }
    }
  ],
  "next_cursor": null
}
```

<!-- run: createWallet 201 WALLET_ID=id -->
```sh
curl -sS "$FIATLESS_URL/api/v1/wallets" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  -H "Idempotency-Key: signup-8842" \
  --json @- <<JSON
{"network": "$NETWORK_ID",
 "external_id": "8842",
 "assets": ["$ASSET_ID"]}
JSON
```

```json
{
  "id": "15a61681-92ec-4551-b5c8-39502f26874f",
  "external_id": "8842",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "network": "bitcoin",
  "address": "tb1p4qhjn9zdvkux4e44uhx8tc55attvtyu358kutcqkudyccelu0wasjpkd5c",
  "assets": [
    "btc"
  ],
  "created_at": "2026-09-24T09:00:00Z"
}
```

<!-- run: getWallet 200 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/wallets/$WALLET_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

```json
{
  "id": "15a61681-92ec-4551-b5c8-39502f26874f",
  "external_id": "8842",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "network": "bitcoin",
  "address": "tb1p4qhjn9zdvkux4e44uhx8tc55attvtyu358kutcqkudyccelu0wasjpkd5c",
  "assets": [
    "btc"
  ],
  "created_at": "2026-09-24T09:00:00Z"
}
```

<!-- run: listBalances 200 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/balances?network=$NETWORK_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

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

<!-- run: createPayout 202 PAYOUT_ID=id -->
```sh
curl -sS "$FIATLESS_URL/api/v1/payouts" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  -H "Idempotency-Key: payout-5521" \
  --json @- <<JSON
{"asset": "$ASSET_ID",
 "amount": "0.1",
 "destination": {"address": "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"},
 "external_id": "payout-5521"}
JSON
```

```json
{
  "id": "aea673d8-a1b8-4950-ac84-920776fe8254",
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
  "external_id": "payout-5521",
  "status": "queued",
  "approval_reason": null,
  "waiting_reason": null,
  "tx_hash": null,
  "failure": null,
  "transaction": null,
  "completed_at": null,
  "created_at": "2026-09-24T09:00:02Z",
  "updated_at": "2026-09-24T09:00:02Z"
}
```

<!-- run: getPayout 200 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/payouts/$PAYOUT_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

```json
{
  "id": "aea673d8-a1b8-4950-ac84-920776fe8254",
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
  "external_id": "payout-5521",
  "status": "queued",
  "approval_reason": null,
  "waiting_reason": null,
  "tx_hash": null,
  "transaction": null,
  "failure": null,
  "created_at": "2026-09-24T09:00:02Z",
  "updated_at": "2026-09-24T09:00:02Z",
  "completed_at": null
}
```

<!-- run: listPayouts 200 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/payouts?external_id=payout-5521" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

```json
{
  "data": [
    {
      "id": "aea673d8-a1b8-4950-ac84-920776fe8254",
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
      "external_id": "payout-5521",
      "status": "queued",
      "approval_reason": null,
      "waiting_reason": null,
      "tx_hash": null,
      "transaction": null,
      "failure": null,
      "created_at": "2026-09-24T09:00:02Z",
      "updated_at": "2026-09-24T09:00:02Z",
      "completed_at": null
    }
  ],
  "next_cursor": null
}
```
