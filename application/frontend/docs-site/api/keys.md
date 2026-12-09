---
title: "Keys"
---

# Keys

## Read the calling key {#getkey}

`getKey` · `GET /api/v1/key` · any key

Returns the id and the scopes of the key that signs this request. Any
valid key reads its own, whatever its scopes, so a client learns what it
may call before it calls it.

```sh
curl -sS "$FIATLESS_URL/api/v1/key" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The calling key. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `id` | string | The key's id in the install's key list, which the audit trail names. |
| `scopes` | enum[] | Every scope the key holds, in alphabetical order. One of `admin:chains`, `admin:metrics`, `admin:sweep`, `ledger:read`, `payouts:write`, `wallets:write`, `webhooks:manage`. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "id": "merchant-backend",
  "scopes": [
    "ledger:read",
    "payouts:write",
    "wallets:write",
    "webhooks:manage"
  ]
}
```
