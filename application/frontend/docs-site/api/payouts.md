---
title: "Payouts"
---

# Payouts

## List payouts {#listpayouts}

`listPayouts` · `GET /api/v1/payouts` · scope `ledger:read`

Returns your payouts, the newest first, each as `getPayout` returns it.
Filter by `external_id` to find the payout you sent with it, or by
`status` to reconcile after missed webhooks; a payout that has no
transaction yet is listed too.

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `cursor` | string | Optional. The previous page's `next_cursor`, passed back as received. Send the same filters with it; `limit` may change between pages. A cursor never expires. A malformed one answers `400` with `invalid_request`. |
| `limit` | integer | Optional. The most rows to return. Default `50`. |
| `external_id` | string | Optional. |
| `status` | enum | Optional. The payout's status. While a reorganisation undoes its transaction it reads `reorged`. A payout the install's approval holds waits as `needs_approval`, before `queued`, until the operator approves or rejects it. One of `needs_approval`, `queued`, `signing`, `broadcast`, `confirming`, `confirmed`, `failed`, `reorged`. |
| `network` | string | Optional. A network's `code`, in any case, or its `id`, from `listNetworks`. A code names the network this install runs for it, so the same code works on a testnet install and a mainnet one. One that names no network of this install answers `400` with `error.field`. |
| `asset` | string | Optional. An asset's `id`, or its `code` in any case, read within `network` when the request names one. A code that names no asset, or more than one, answers `400` with `error.field`, the candidates' ids in its message. |
| `created_from` | date-time | Optional. Inclusive RFC 3339 lower time boundary. |
| `created_to` | date-time | Optional. Exclusive RFC 3339 upper time boundary. |

```sh
curl -sS "$FIATLESS_URL/api/v1/payouts" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | One page of payouts, the newest first. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | The read took more than 15 seconds and was stopped; ask again with a narrower filter or a smaller `limit`. The code is `service_unavailable`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `data` | [Payout](payouts.md#getpayout)[] |  |
| `next_cursor` | string or null | Pass it back as `cursor` for the next page; null on the last page. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "data": [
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
      "waiting_reason": null,
      "tx_hash": null,
      "transaction": null,
      "failure": null,
      "created_at": "2026-12-09T07:41:52.195156Z",
      "updated_at": "2026-12-09T07:41:52.195156Z",
      "completed_at": null,
      "approval_reason": null
    }
  ],
  "next_cursor": null
}
```

## Create payout {#createpayout}

`createPayout` · `POST /api/v1/payouts` · scope `payouts:write`

Queues a payout from your treasury. `202` means the payout is stored,
not sent: follow it with `getPayout` or its `payout.*` events.

`available` in `listBalances` must cover the amount, and the native
asset's `available` the network fee. While `spendable` is `true`, a
payout it does not cover fails with `insufficient_balance`, and nothing
is sent. One it covers but the treasury cannot fund yet stays `queued`,
spending no attempt, with `waiting_reason` `treasury_underfunded`,
until the treasury can fund it. While `spendable` is `false` because a
reorg is being resolved, the payout waits with `reorg_in_progress`;
while the network's scanner has stopped (stale, halted or failing) or
is at least its confirmation count behind, or a restored database's
recovery waits for the operator, with `network_unavailable`.
`getPayout` names every other wait.

On native XRP and SOL, a payout that reaches into the treasury's
reserve is not refused: it waits like one the treasury cannot fund. On
EVM and Bitcoin the fee is priced after the claim: a payout whose fee
`available` cannot cover may first wait with `treasury_underfunded`,
then fails with `insufficient_balance` once the treasury can fund it.
An XRPL issued-currency payout whose treasury trust line refuses to
send for more than its balance, such as one its issuer froze, does not
wait: it fails at once with the refusal as `failure.code`, for example
`trust_line_is_frozen_by_the_issuer`. So does one of a currency whose
issuer set Global Freeze (`issuer_global_freeze`) or charges a
transfer fee (`issuer_transfer_fee_unsupported`), or whose issuer's
NoRipple on both trust lines stops the payment (`issuer_blocks_rippling`).

On Solana, XRPL and Bitcoin the network's node runs each payout before
it is signed. One the node would refuse fails at once with
`node_refuses_the_transfer`, unsigned and paying no fee. On XRPL a
refusal about the destination fails with a code that names it instead:
`destination_account_below_reserve` when the destination has no
account and the payout is less than the network's base reserve, which
a payment that creates an account must carry (1 XRP on mainnet when
this was written), `destination_account_not_found`,
`destination_tag_required`, or `destination_refuses_the_sender` when
the destination takes payments only from senders it authorized. A Bitcoin
payout below its destination's dust limit is refused here with `422`
and `amount_below_dust_limit`, since no node relays such an output.
An amount above what one transfer of the asset can carry (64 bits of
base units for BTC, XRP, TRX and Solana assets, 256 bits for EVM and
TRC-20 tokens) is refused with `400` and `invalid_request`.

On Tron and EVM each token payout is simulated before it is signed.
One the token refuses, as under its issuer's blacklist or pause, fails
at once, unsigned and paying no fee: `token_refuses_the_transfer` when
the token refuses this destination or amount, and
`token_refuses_the_treasury` when it refuses every transfer from the
treasury.

The install's operator may hold payouts for approval: in `auto`, the
default, a payout over one of the install's USD limits, to an address
the install has not paid before once the last 24 hours' payouts to
such addresses pass the operator's budget for them, of an asset with
no fresh USD rate, or of a coin whose price sources changed in the
last 24 hours or whose rate is more than 25% below the highest its
payouts had in that time, answers `202` with `status` `needs_approval`
and the reason in `approval_reason`; in `manual` every payout does.
Nothing is refused for it and nothing is sent until the operator
approves it, which queues it (`payout.queued`), or rejects it, which
fails it with `rejected_by_operator` (`payout.failed`).
`payout.needs_approval` tells you it waits.

A queued payout that can never be paid, one its lane set aside or one
requested more than an hour ago, may be failed by an operator with
`failed_by_operator`. Nothing was sent, and the amount and fee are
available again. So may a Bitcoin payout one of whose coins another
transaction spent, which none of its signed versions can then pay,
with `coins_spent_elsewhere`.

`external_id`, your own reference for the payout, makes a retry safe
at any age: every payout keeps it for good, so a repeat with the same
`external_id` and body queues nothing and answers with the payout as it
is now, with `Idempotent-Replayed`, however late it comes and whatever
its key. With another asset, amount, destination or `fee_policy` it
answers `409` with `resource_conflict`, and nothing is queued. A
payout's `external_id` names that one payout for good, unlike a
customer address's, which names a customer: give each payout its own.

<p class="fl-label">Headers</p>

| Name | Type | Note |
|---|---|---|
| `Idempotency-Key` | string | Optional. Optional: the payout's `external_id` already makes a retry safe at any age. A key sent works as on `createWallet`, except that a repeat answers with the payout as it is now: another body answers `409` with `idempotency_key_conflict`, and the install keeps the key for 24 hours. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `network` | string | Optional. The network to pay on: its `code`, in any case, or its `id`, from `listNetworks`. Optional: an asset's `id` already names its network. One that names no network of this install answers `400` with `error.field`. |
| `asset` | string | Required. The asset to pay: its `id`, or its `code` in any case, read within `network` when the request names one. A code that names no asset, or more than one (USDT on two networks, a token and its bridged copy), answers `400` with `error.field` and the candidates' ids; it is never guessed. An asset not on `network`, or not active, is refused too. |
| `destination` | object | Required. |
| `destination.address` | string | Required. The receiver's address, in the network's own format: Bitcoin P2PKH, P2SH, P2WPKH, P2WSH or P2TR, other witness versions refused; EIP-55 checksummed on EVM chains; TRON Base58Check; a Solana public key; an XRPL classic address. Known burn addresses are refused. Two spellings of one address are the same request. |
| `destination.tag` | integer or null | Optional. The XRPL destination tag, when the receiver needs one. Only XRPL takes one. |
| `amount` | string | Required. A decimal string greater than zero. Trailing zeroes are accepted, as in `125.500000`, and dropped: the payout stores and returns `125.5`. JSON numbers and exponent notation are refused. |
| `fee_policy` | enum | Optional. How fast an EVM payout pays to land: `fast` pays a higher priority fee and lands sooner, `slow` a lower one. Only EVM networks take a choice: on Bitcoin, TRON, Solana and XRPL every payout pays its network's one fee, so `slow` or `fast` answers `400` with `error.field`, and a payout shows `null`. Leaving it out is the same request as `normal`. One of `slow`, `normal`, `fast`. Default `normal`. |
| `external_id` | string | Required. Your reference for the payout, unique across the install for good. A repeat with the same `external_id` and body returns the first response at any age; with another body it answers `409`. Control, format (such as bidirectional or zero-width), line separator and replacement (U+FFFD) characters are refused. |

```sh
curl -sS "$FIATLESS_URL/api/v1/payouts" \
  -H "Authorization: Bearer $FIATLESS_KEY" \
  -H "Idempotency-Key: $IDEMPOTENCY_KEY" \
  --json @- <<JSON
{
  "asset": "usdt",
  "amount": "1",
  "destination": {
    "address": "$ADDRESS"
  },
  "external_id": "$EXTERNAL_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `202` | The payout is queued or waits for approval, or this is a replay of the same request. Headers: `Location`, `Idempotent-Replayed`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `409` | The key was used for another request, or the resource's state refuses the call, as for a payout `external_id` already used with another body. The codes are `idempotency_key_conflict` and `resource_conflict`, on `createWallet` `network_halted`, and on the webhook calls `webhook_endpoint_limit_reached`, `webhook_endpoint_disabled` and `webhook_delivery_not_failed`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `422` | The asset cannot be used for this call, the amount has more precision than the asset, or a Bitcoin payout is below its destination's dust limit. The codes are `asset_unavailable`, `invalid_amount_precision` and `amount_below_dust_limit`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">202 Accepted</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `network_id` | uuid | The network of `asset_id`. |
| `network` | string | The network's `code`, as `listNetworks` reports it, such as `tron`. |
| `asset_id` | uuid |  |
| `asset` | string | The asset's `code`, as `listAssets` reports it, such as `usdt`. Two assets of one network can share a code; `asset_id` names the one. |
| `destination` | object |  |
| `destination.address` | string |  |
| `destination.tag` | integer or null |  |
| `amount` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `fee_policy` | enum or null | The payout's `fee_policy` on an EVM network; null on every other, where it decides nothing. One of `slow`, `normal`, `fast`. Default `normal`. |
| `external_id` | string or null | Your reference for the payout, as you sent it. |
| `status` | enum | The payout's status. While a reorganisation undoes its transaction it reads `reorged`. A payout the install's approval holds waits as `needs_approval`, before `queued`, until the operator approves or rejects it. One of `needs_approval`, `queued`, `signing`, `broadcast`, `confirming`, `confirmed`, `failed`, `reorged`. |
| `approval_reason` | string or null | Why the install held the payout for an operator's approval, such as `over the 25,000 USD limit for 24 hours (25,400 USD in the last 24 hours)`, or for an address the install has not paid before, a reason that starts `new address`; kept once it is approved or rejected, and null for a payout that never waited. |
| `waiting_reason` | enum or null | Why a `queued` payout waits; null while nothing holds it, in any other status, and in the `202` of a new payout. One of `treasury_underfunded`, `treasury_busy`, `treasury_nonce_drift`, `network_unavailable`, `reorg_in_progress`, `needs_operator`, `retry_scheduled`. |
| `tx_hash` | string or null | The transaction hash, once sent. |
| `transaction` | [Transaction](transactions.md#gettransaction) or null | The linked transaction, as `getTransaction` returns it; its `id` is the transaction's id. |
| `failure` | object or null | Why a payout failed. A failed payout is final; create a new one to try again. |
| `failure.code` | enum | Why the payout failed; branch on it, not on `message`. One of `insufficient_balance`, `attempts_exhausted`, `failed_by_operator`, `rejected_by_operator`, `protocol_execution_failed`, `signing_failed`, `network_not_wired`, `nonce_consumed_elsewhere`, `coins_spent_elsewhere`, `amount_below_dust_limit`, `token_refuses_the_transfer`, `token_refuses_the_treasury`, `node_refuses_the_transfer`, `destination_account_below_reserve`, `destination_account_not_found`, `destination_tag_required`, `destination_refuses_the_sender`, `trust_line_is_frozen_by_the_issuer`, `trust_line_is_frozen_by_this_deployment`, `holder_is_not_authorized_by_the_issuer`, `trust_line_limit_leaves_no_room`, `issuer_is_not_approved`, `asset_is_not_an_xrpl_issued_currency`, `issuer_global_freeze`, `issuer_transfer_fee_unsupported`, `issuer_blocks_rippling`, `payout_failed`. |
| `failure.message` | string | A message for people; never a provider's response, a secret or a stack trace. |
| `created_at` | date-time |  |
| `updated_at` | date-time |  |
| `completed_at` | date-time or null |  |

<p class="fl-caption">Example · 202 Accepted</p>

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
  "waiting_reason": null,
  "tx_hash": null,
  "failure": null,
  "transaction": null,
  "completed_at": null,
  "created_at": "2026-12-09T07:41:52.195156Z",
  "updated_at": "2026-12-09T07:41:52.195156Z",
  "approval_reason": null
}
```

## Get payout {#getpayout}

`getPayout` · `GET /api/v1/payouts/{id}` · scope `ledger:read`

Returns a payout with its status, its transaction once one is linked,
and why it failed or why it waits.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/payouts/$PAYOUT_ID" \
  -H "Authorization: Bearer $FIATLESS_KEY"
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The payout as it is now. |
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
| `network_id` | uuid | The network of `asset_id`. |
| `network` | string | The network's `code`, as `listNetworks` reports it, such as `tron`. |
| `asset_id` | uuid |  |
| `asset` | string | The asset's `code`, as `listAssets` reports it, such as `usdt`. Two assets of one network can share a code; `asset_id` names the one. |
| `destination` | object |  |
| `destination.address` | string |  |
| `destination.tag` | integer or null |  |
| `amount` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `fee_policy` | enum or null | The payout's `fee_policy` on an EVM network; null on every other, where it decides nothing. One of `slow`, `normal`, `fast`. Default `normal`. |
| `external_id` | string or null | Your reference for the payout, as you sent it. |
| `status` | enum | The payout's status. While a reorganisation undoes its transaction it reads `reorged`. A payout the install's approval holds waits as `needs_approval`, before `queued`, until the operator approves or rejects it. One of `needs_approval`, `queued`, `signing`, `broadcast`, `confirming`, `confirmed`, `failed`, `reorged`. |
| `approval_reason` | string or null | Why the install held the payout for an operator's approval, such as `over the 25,000 USD limit for 24 hours (25,400 USD in the last 24 hours)`, or for an address the install has not paid before, a reason that starts `new address`; kept once it is approved or rejected, and null for a payout that never waited. |
| `waiting_reason` | enum or null | Why a `queued` payout waits; null while nothing holds it, in any other status, and in the `202` of a new payout. One of `treasury_underfunded`, `treasury_busy`, `treasury_nonce_drift`, `network_unavailable`, `reorg_in_progress`, `needs_operator`, `retry_scheduled`. |
| `tx_hash` | string or null | The transaction hash, once sent. |
| `transaction` | [Transaction](transactions.md#gettransaction) or null | The linked transaction, as `getTransaction` returns it; its `id` is the transaction's id. |
| `failure` | object or null | Why a payout failed. A failed payout is final; create a new one to try again. |
| `failure.code` | enum | Why the payout failed; branch on it, not on `message`. One of `insufficient_balance`, `attempts_exhausted`, `failed_by_operator`, `rejected_by_operator`, `protocol_execution_failed`, `signing_failed`, `network_not_wired`, `nonce_consumed_elsewhere`, `coins_spent_elsewhere`, `amount_below_dust_limit`, `token_refuses_the_transfer`, `token_refuses_the_treasury`, `node_refuses_the_transfer`, `destination_account_below_reserve`, `destination_account_not_found`, `destination_tag_required`, `destination_refuses_the_sender`, `trust_line_is_frozen_by_the_issuer`, `trust_line_is_frozen_by_this_deployment`, `holder_is_not_authorized_by_the_issuer`, `trust_line_limit_leaves_no_room`, `issuer_is_not_approved`, `asset_is_not_an_xrpl_issued_currency`, `issuer_global_freeze`, `issuer_transfer_fee_unsupported`, `issuer_blocks_rippling`, `payout_failed`. |
| `failure.message` | string | A message for people; never a provider's response, a secret or a stack trace. |
| `created_at` | date-time |  |
| `updated_at` | date-time |  |
| `completed_at` | date-time or null |  |

<p class="fl-caption">Example · 200 OK</p>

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
  "waiting_reason": null,
  "tx_hash": null,
  "transaction": null,
  "failure": null,
  "created_at": "2026-12-09T07:41:52.195156Z",
  "updated_at": "2026-12-09T07:41:52.195156Z",
  "completed_at": null,
  "approval_reason": null
}
```
