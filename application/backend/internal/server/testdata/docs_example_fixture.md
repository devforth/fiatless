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
  "page": {
    "next_cursor": null,
    "has_more": false
  }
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
      "id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
      "coin_id": "d98a87b3-39c5-5d08-9340-032cc013bd6f",
      "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "asset_key": "native",
      "standard": "native",
      "amount_model": "atomic_integer",
      "decimals": 8,
      "onchain_identity": {
        "kind": "native"
      },
      "name": "Bitcoin",
      "symbol": "BTC",
      "logo_url": "/static/btc.svg",
      "state": "active",
      "reason_code": null,
      "capabilities": {
        "deposit": true,
        "withdraw": true,
        "sweep": false
      },
      "allowlist_revision": 1,
      "verified_position": 0,
      "verified_block_hash": null,
      "verification": {
        "source": "provisioning:bitcoin"
      },
      "created_at": "2026-09-24T09:00:00Z"
    }
  ],
  "page": {
    "next_cursor": null,
    "has_more": false
  }
}
```

<!-- run: createWallet 202 WALLET_ID=id -->
```sh
curl -sS "$FIATLESS_URL/api/v1/wallets" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  -H "Idempotency-Key: signup-8842" \
  --json @- <<JSON
{"network_id": "$NETWORK_ID",
 "external_id": "8842",
 "asset_ids": ["$ASSET_ID"]}
JSON
```

```json
{
  "id": "15a61681-92ec-4551-b5c8-39502f26874f",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "external_id": "8842",
  "address_type": "p2tr",
  "address": null,
  "routing_tag": null,
  "status": "queued",
  "history_sync": {
    "status": "pending",
    "completed_at": null,
    "failure": null
  },
  "asset_ids": [
    "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9"
  ],
  "failure": null,
  "created_at": "2026-09-24T09:00:00Z",
  "updated_at": "2026-09-24T09:00:00Z"
}
```

One allocation cycle runs after every block, so the address is ready here.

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
  "address": "tb1p4qhjn9zdvkux4e44uhx8tc55attvtyu358kutcqkudyccelu0wasjpkd5c",
  "address_type": "p2tr",
  "routing_tag": null,
  "status": "active",
  "history_sync": {
    "status": "pending",
    "completed_at": null,
    "failure": null
  },
  "asset_ids": [
    "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9"
  ],
  "failure": null,
  "created_at": "2026-09-24T09:00:00Z",
  "updated_at": "2026-09-24T09:00:01Z"
}
```

<!-- run: listBalances 200 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/balances?network_id=$NETWORK_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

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

<!-- run: createWithdrawal 202 WITHDRAWAL_ID=id -->
```sh
curl -sS "$FIATLESS_URL/api/v1/withdrawals" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  -H "Idempotency-Key: payout-5521" \
  --json @- <<JSON
{"source": "treasury",
 "asset_id": "$ASSET_ID",
 "amount": "0.1",
 "destination": {"address": "tb1qw508d6qejxtdg4y5r3zarvary0c5xw7kxpjzsx"},
 "fee_policy": "normal"}
JSON
```

```json
{
  "id": "aea673d8-a1b8-4950-ac84-920776fe8254",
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
  "external_id": null,
  "status": "queued",
  "last_settled_status": "queued",
  "waiting_reason": null,
  "chain_transaction_id": null,
  "tx_hash": null,
  "failure": null,
  "transaction": null,
  "completed_at": null,
  "created_at": "2026-09-24T09:00:02Z",
  "updated_at": "2026-09-24T09:00:02Z"
}
```

<!-- run: getWithdrawal 200 -->
```sh
curl -sS "$FIATLESS_URL/api/v1/withdrawals/$WITHDRAWAL_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

```json
{
  "id": "aea673d8-a1b8-4950-ac84-920776fe8254",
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
  "external_id": null,
  "status": "queued",
  "last_settled_status": "queued",
  "waiting_reason": "network_unavailable",
  "chain_transaction_id": null,
  "tx_hash": null,
  "transaction": null,
  "failure": null,
  "created_at": "2026-09-24T09:00:02Z",
  "updated_at": "2026-09-24T09:00:02Z",
  "completed_at": null
}
```
