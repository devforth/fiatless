---
title: "HTTP API"
---

# HTTP API

The calls behind the operator console and the metrics scrape.

Each example reads two exported variables: `FIATLESS_URL`, the api's origin, and `FIATLESS_KEY`, a key holding the call's scope. curl 8.3 or later reads the key by name, so it never shows on a command line.

| Operation | Request | Scope |
|---|---|---|
| [`getTreasury`](#gettreasury) | `GET /api/v1/admin/treasury` | `admin:chains` |
| [`countTreasury`](#counttreasury) | `POST /api/v1/admin/treasury/counts` | `admin:chains` |
| [`creditDepositGap`](#creditdepositgap) | `POST /api/v1/admin/deposit-gaps/{id}/credit` | `admin:chains` |
| [`reviewUnrequestedArrivals`](#reviewunrequestedarrivals) | `GET /api/v1/admin/transactions/{id}/unrequested-arrivals` | `admin:chains` |
| [`resolveUnrequestedArrivals`](#resolveunrequestedarrivals) | `POST /api/v1/admin/transactions/{id}/unrequested-arrivals` | `admin:chains` |
| [`listTreasuryBindings`](#listtreasurybindings) | `GET /api/v1/admin/treasury-bindings` | `admin:chains` |
| [`startNetworkOver`](#startnetworkover) | `POST /api/v1/admin/treasury-bindings/{id}/start-over` | `admin:chains` |
| [`failPayout`](#failpayout) | `POST /api/v1/admin/payouts/{id}/fail` | `admin:chains` |
| [`releaseRepeatedPayout`](#releaserepeatedpayout) | `POST /api/v1/admin/payouts/{id}/release` | `admin:chains` |
| [`getPayoutSends`](#getpayoutsends) | `GET /api/v1/admin/payout-sends` | `admin:chains` |
| [`setPayoutSends`](#setpayoutsends) | `POST /api/v1/admin/payout-sends` | `admin:chains` |
| [`resolveCase`](#resolvecase) | `POST /api/v1/admin/cases/{id}/resolve` | `admin:chains` |
| [`getPayoutApproval`](#getpayoutapproval) | `GET /api/v1/admin/payout-approval` | `admin:chains` |
| [`setPayoutApproval`](#setpayoutapproval) | `POST /api/v1/admin/payout-approval` | `admin:chains` |
| [`approvePayout`](#approvepayout) | `POST /api/v1/admin/payouts/{id}/approve` | `admin:chains` |
| [`rejectPayout`](#rejectpayout) | `POST /api/v1/admin/payouts/{id}/reject` | `admin:chains` |
| [`failConsumedNoncePayout`](#failconsumednoncepayout) | `POST /api/v1/admin/payouts/{id}/fail-consumed-nonce` | `admin:chains` |
| [`estimatePayoutFee`](#estimatepayoutfee) | `GET /api/v1/admin/payouts/fee-estimate` | `admin:chains` |
| [`sweepNow`](#sweepnow) | `POST /api/v1/sweeps/sessions` | `admin:sweep` |
| [`listSweeps`](#listsweeps) | `GET /api/v1/sweeps` | `admin:sweep` |
| [`listSweepAssets`](#listsweepassets) | `GET /api/v1/sweeps/assets` | `admin:sweep` |
| [`setSweepPolicy`](#setsweeppolicy) | `POST /api/v1/sweeps/assets/{asset_id}` | `admin:sweep` |
| [`setAutoSweep`](#setautosweep) | `POST /api/v1/sweeps/networks/{network_id}` | `admin:sweep` |
| [`clearNetworkHalt`](#clearnetworkhalt) | `POST /api/v1/admin/networks/{network_id}/clear-halt` | `admin:chains` |
| [`setAssetCapability`](#setassetcapability) | `POST /api/v1/admin/assets/{asset_id}/capability` | `admin:chains` |
| [`listKnownEVMChains`](#listknownevmchains) | `GET /api/v1/networks/evm/available` | `admin:chains` |
| [`addEVMNetwork`](#addevmnetwork) | `POST /api/v1/networks` | `admin:chains` |
| [`setConfirmationPolicy`](#setconfirmationpolicy) | `POST /api/v1/networks/{network_id}/confirmation-policy` | `admin:chains` |
| [`setFeePolicy`](#setfeepolicy) | `POST /api/v1/networks/{network_id}/fee-policy` | `admin:chains` |
| [`describeToken`](#describetoken) | `GET /api/v1/networks/{network_id}/assets/describe` | `admin:chains` |
| [`admitToken`](#admittoken) | `POST /api/v1/networks/{network_id}/assets` | `admin:chains` |
| [`enableToken`](#enabletoken) | `POST /api/v1/networks/{network_id}/assets/{asset_id}/enable` | `admin:chains` |
| [`createCoin`](#createcoin) | `POST /api/v1/coins` | `admin:chains` |
| [`setCoinRateSources`](#setcoinratesources) | `POST /api/v1/coins/{id}/rate-sources` | `admin:chains` |
| [`getBitcoinFlow`](#getbitcoinflow) | `GET /api/v1/transactions/{id}/bitcoin-flow` | `admin:chains` |
| [`listRateSources`](#listratesources) | `GET /api/v1/admin/rates/sources` | `admin:chains` |
| [`setRateSourceState`](#setratesourcestate) | `POST /api/v1/admin/rates/sources` | `admin:chains` |
| [`getMetrics`](#getmetrics) | `GET /api/v1/admin/metrics` | `admin:metrics` |
| [`getWebhookPrivateAddresses`](#getwebhookprivateaddresses) | `GET /api/v1/admin/webhooks/private-addresses` | `admin:chains` |
| [`setWebhookPrivateAddresses`](#setwebhookprivateaddresses) | `POST /api/v1/admin/webhooks/private-addresses` | `admin:chains` |

## Treasury

Custody against the ledger, the Count, deposit gaps and a payment's unrequested arrivals.

### Get treasury custody {#gettreasury}

`getTreasury` · `GET /api/v1/admin/treasury` · scope `admin:chains`

For the operator console. Every network's treasury, per asset: what is
on chain at the install's addresses (`custody`), what the ledger counts
for the treasury at the same position (`counted`), and the difference
(`gap`) a Count can credit.

`custody` is the latest reading of the treasury at one block, plus what
the install's other addresses hold by their recorded movements at that
block; it is `null` until something has read the treasury. An XRPL
issued currency is read from the treasury's own trust line, so one the
treasury issues itself stays `null`. `counted` and
`gap` are `null` until the reading's block is settled: covered by the
scanner, with nothing of the install's at or below it still unconfirmed,
unsettled, unlinked or unposted. `gap_state` says what the Count can do:
`countable` for a positive gap, `negative` when the ledger counts more
than the chain holds, which is an alarm, `none`, `not_settled` with
`not_settled_reason`, or `not_read`.

`payable` is the most a new payout of the asset can take now: never more
than the ledger's balance net of every hold and of the most the payout's
own fee can hold there, or what the network's payout gate admits from the
treasury net of the configured fee ceiling and the balance the treasury
must keep. The gate's treasury is the reading less
what the ledger took from the treasury above it. It is `0` where no
payout lane runs, and for a Solana token: its gate pays from the
associated token account alone, which no reading records. It is also
`0` for an XRPL issued currency whose treasury line refuses to send for
more than its balance, such as while its issuer has frozen it, and
while `transfer_refusal` says why since when.

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/treasury" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | Every treasury, networks by name and native assets first. Headers: `Cache-Control`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `networks` | object[] |  |
| `networks[].network_id` | uuid |  |
| `networks[].name` | string |  |
| `networks[].namespace` | string or null | The network's family, such as `eip155` or `tron`; null before its runtime identity exists. |
| `networks[].assets` | object[] | Every asset that is active, read or on the ledger, the native asset first. |
| `networks[].assets[].asset_id` | uuid |  |
| `networks[].assets[].symbol` | string |  |
| `networks[].assets[].decimals` | integer or null | Null for an XRPL issued currency, which has no fixed scale. |
| `networks[].assets[].custody` | object or null |  |
| `networks[].assets[].custody.amount` | string | `treasury` plus `deposits`: what is on chain at the install's addresses. |
| `networks[].assets[].custody.treasury` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `networks[].assets[].custody.deposits` | string | The install's other addresses, by their recorded movements at `position`. |
| `networks[].assets[].custody.staked` | string or null | What the treasury holds staked at `position`, such as TRX frozen or still unfreezing. Shown apart: never in `amount` or the gap. Null when the reading has none. |
| `networks[].assets[].custody.deposits_complete` | boolean | False while a customer address's history is still being read. |
| `networks[].assets[].custody.position` | integer |  |
| `networks[].assets[].custody.block_hash` | string or null |  |
| `networks[].assets[].custody.read_at` | date-time |  |
| `networks[].assets[].custody.source` | enum | One of `node`, `recorded`. |
| `networks[].assets[].custody.verifying` | string or null | `amount` moved by the install's addresses' confirmed movements in blocks after `position`: what the chain holds now, shown as verifying until a reading at or after those blocks lands. Null when nothing moved. No payout ceiling, gap or Count reads it. |
| `networks[].assets[].counted` | string or null | What the ledger counts for the treasury at the reading's position; null until it is settled. |
| `networks[].assets[].gap` | string or null | The treasury on chain minus `counted`; null until the position is settled. |
| `networks[].assets[].gap_state` | enum | One of `not_read`, `not_settled`, `none`, `countable`, `negative`. |
| `networks[].assets[].not_settled_reason` | enum or null | Why the position is not settled; null unless `gap_state` is `not_settled`. One of `not_read`, `evaluating`, `awaiting_new_reading`, `not_covered`, `reading_orphaned`, `payout_landed_after_failure`, `account_frozen`, `movement_unconfirmed`, `payout_unsettled`, `sweep_unlinked`, `movement_unposted`. |
| `networks[].assets[].ledger` | object |  |
| `networks[].assets[].ledger.confirmed` | string | Canonical signed plain decimal output. Zero has no sign; non-zero values have no exponent, leading zeroes, or insignificant trailing fractional zeroes. Balance deficits are represented exactly instead of being clamped to zero. |
| `networks[].assets[].ledger.held` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `networks[].assets[].ledger.available` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `networks[].assets[].payable` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `networks[].assets[].transfer_refusal` | object or null | Why `payable` reads `0`, and since when; null while nothing refuses the asset. `token_refuses_the_treasury`: the token refuses the treasury's own transfer, as under its issuer's freeze of the treasury or a pause of the token, so its sweeps wait and its payouts fail; it lifts by itself once the token accepts that transfer again. `node_refuses_the_transfer`: the network's node refused the asset's last payout in a dry run; it lifts once a payout's dry run passes. |
| `networks[].assets[].transfer_refusal.code` | enum | One of `token_refuses_the_treasury`, `node_refuses_the_transfer`. |
| `networks[].assets[].transfer_refusal.since` | date-time |  |
| `networks[].assets[].funding` | object |  |
| `networks[].assets[].funding.automatic` | boolean | True while the ledger counts the treasury's outside movements by itself. |
| `networks[].assets[].funding.reason` | enum or null | Why not; null while `automatic`. `family_off`: this treasury does not qualify for automatic counting, so each top-up is a gap to Count. `needs_count`: counting starts with a first Count. `history_incomplete`: it starts once the treasury's history is read. `history_unproven`: the history cannot prove the treasury's starting balance, so a first Count sets it. `over_the_cap`: too many past movements to post at once; a Count of the gap covers them. `catching_up`: it starts at the ledger's next pass. One of `family_off`, `needs_count`, `history_incomplete`, `history_unproven`, `over_the_cap`, `catching_up`. |
| `networks[].assets[].funding.counted_since` | date-time or null |  |
| `networks[].assets[].funding.last_count` | object or null |  |
| `networks[].assets[].funding.last_count.position` | integer |  |
| `networks[].assets[].funding.last_count.at` | date-time |  |
| `networks[].assets[].funding.last_count.by` | string |  |
| `networks[].assets[].funding.last_count.amount` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "networks": [
    {
      "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "name": "Bitcoin",
      "namespace": "bip122",
      "assets": [
        {
          "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
          "symbol": "BTC",
          "decimals": 8,
          "custody": {
            "amount": "0.55",
            "treasury": "0.55",
            "deposits": "0",
            "staked": null,
            "deposits_complete": true,
            "position": 100,
            "block_hash": "00000000d3545d075f2c4621d3e8df9ea7aeb2ef271094eee25a550d931e8c7e",
            "read_at": "2026-12-09T07:41:51.540035Z",
            "source": "node",
            "verifying": null
          },
          "counted": "0.5",
          "gap": "0.05",
          "gap_state": "countable",
          "not_settled_reason": null,
          "ledger": {
            "confirmed": "0.5",
            "held": "0",
            "available": "0.5"
          },
          "payable": "0.4992167",
          "transfer_refusal": null,
          "funding": {
            "automatic": true,
            "reason": null,
            "counted_since": "2026-12-09T07:41:51.494385Z",
            "last_count": null
          }
        }
      ]
    },
    {
      "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
      "name": "Ethereum",
      "namespace": "eip155",
      "assets": [
        {
          "asset_id": "e6af77d7-aabc-5c3f-93c2-6fd13ea974c8",
          "symbol": "ETH",
          "decimals": 18,
          "custody": {
            "amount": "1.5",
            "treasury": "1.5",
            "deposits": "0",
            "staked": null,
            "deposits_complete": true,
            "position": 100,
            "block_hash": "0x6e54eeb090063163004d0a845f61a522fe0892bdd1bc80bbcdf46f1bdef300e4",
            "read_at": "2026-12-09T07:41:51.54053Z",
            "source": "node",
            "verifying": null
          },
          "counted": "1.5",
          "gap": "0",
          "gap_state": "none",
          "not_settled_reason": null,
          "ledger": {
            "confirmed": "1.5",
            "held": "0",
            "available": "1.5"
          },
          "payable": "0",
          "transfer_refusal": null,
          "funding": {
            "automatic": true,
            "reason": null,
            "counted_since": "2026-12-09T07:41:51.494636Z",
            "last_count": null
          }
        },
        {
          "asset_id": "5ebf5b52-2bfc-5709-b8ea-2eca209448d5",
          "symbol": "USDT",
          "decimals": 6,
          "custody": {
            "amount": "1000",
            "treasury": "1000",
            "deposits": "0",
            "staked": null,
            "deposits_complete": true,
            "position": 100,
            "block_hash": "0x6e54eeb090063163004d0a845f61a522fe0892bdd1bc80bbcdf46f1bdef300e4",
            "read_at": "2026-12-09T07:41:51.540464Z",
            "source": "node",
            "verifying": null
          },
          "counted": "1000",
          "gap": "0",
          "gap_state": "none",
          "not_settled_reason": null,
          "ledger": {
            "confirmed": "1000",
            "held": "0",
            "available": "1000"
          },
          "payable": "0",
          "transfer_refusal": null,
          "funding": {
            "automatic": true,
            "reason": null,
            "counted_since": "2026-12-09T07:41:51.494672Z",
            "last_count": null
          }
        }
      ]
    }
  ]
}
```

### Count treasury money {#counttreasury}

`countTreasury` · `POST /api/v1/admin/treasury/counts` · scope `admin:chains`

For the operator console. Credits the treasury gap of one asset, at the
position the treasury was read at, as one operator adjustment with an
audit event. From then on the ledger's automatic counting posts only
what lies above that position, so nothing is counted twice. The first
Count on a network whose outside movements are counted automatically
opens that counting.

Send the asset's `asset_id`, which names its network, back with the
`position` and the `gap` the overview showed as `expected_gap`, a
`reason`, and the id of the audit event the console recorded for the
person, a few minutes ago at most, for this network, asset, position
and gap. An `expected_gap` of `0` starts the automatic counting of an
asset with no gap whose `funding.reason` is `needs_count`: it credits
nothing and records no audit event of its own. The call is refused
with `409` when the reading has moved (`reading_moved`), the position
is not settled (`not_settled`, with the failing
`not_settled_reason`), the gap changed or was already counted
(`count_stale`), there is nothing to count (`nothing_to_count`), or the
ledger counts more than the chain holds (`negative_gap`).

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `asset_id` | uuid | Required. The asset's `id`; it names the network. |
| `position` | integer | Required. The reading's position, as the overview showed it. |
| `expected_gap` | any | Required. The gap the overview showed; a different gap refuses the Count. `0` starts counting an asset with no gap that waits for its first Count. |
| `reason` | string | Required. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/treasury/counts" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "asset_id": "$ASSET_ID",
  "position": 0,
  "expected_gap": "$EXPECTED_GAP",
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `201` | The count and the adjustment that credited it. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The Count was refused; `error.code` is `reading_moved`, `not_settled` (with `error.not_settled_reason`), `count_stale`, `nothing_to_count` or `negative_gap`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">201 Created</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `network_id` | uuid |  |
| `asset_id` | uuid |  |
| `position` | integer |  |
| `block_hash` | string or null |  |
| `treasury_custody` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `counted` | string | Canonical signed plain decimal output. Zero has no sign; non-zero values have no exponent, leading zeroes, or insignificant trailing fractional zeroes. Balance deficits are represented exactly instead of being clamped to zero. |
| `gap` | string | What the adjustment credited; `0` for a Count that started counting. |
| `posting_id` | uuid or null | The adjustment that credited `gap`; null when `gap` is `0`. |
| `audit_event_id` | uuid or null | The Count's own audit event; null when `gap` is `0`. |
| `console_audit_event_id` | uuid |  |
| `reason` | string |  |
| `by` | string | The person the console's audit event names. |
| `at` | date-time |  |

<p class="fl-caption">Example · 201 Created</p>

```json
{
  "id": "3fe22cdb-05f2-5024-ae49-d7e677799242",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
  "position": 100,
  "block_hash": "00000000d3545d075f2c4621d3e8df9ea7aeb2ef271094eee25a550d931e8c7e",
  "treasury_custody": "0.55",
  "counted": "0.5",
  "gap": "0.05",
  "posting_id": "fe87062c-c917-537d-87af-9b611b747a0b",
  "audit_event_id": "5383a7a2-4ed9-5b7b-90f7-5fef0d6a90d8",
  "console_audit_event_id": "22fa5be6-0c30-5c8e-8ace-29f7f4b82ca8",
  "reason": "Top-up from the old exchange account",
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:51.920797Z"
}
```

### Credit a deposit gap {#creditdepositgap}

`creditDepositGap` · `POST /api/v1/admin/deposit-gaps/{id}/credit` · scope `admin:chains`

For the operator console. Credits one open deposit gap, money a
customer address holds on chain that no decoded deposit accounts for,
to that address's customer: one operator adjustment with an audit
event, and a `wallet.deposit_credited` event to every webhook
endpoint. Nothing is credited automatically. On every network but
Bitcoin a sweep then moves the credited money with the rest of the
address's balance.

Send back the `gap` the console showed as `expected_gap`, a `reason`,
optionally the `tx_hash` of the transaction the deposit came in, and
the id of the audit event the console recorded for the person, a few
minutes ago at most, for this gap, amount, reason and hash. A second
call for a gap already credited returns the first credit with `200`
and writes nothing. The call is refused with `409` when the chain and
the ledger agree again (`gap_not_open`), the gap or the ledger at
its block changed or is still changing, as while the wallet's history
is walked or a movement at or below the block confirms (`gap_changed`),
the ledger counts more than the chain holds
(`ledger_above_chain`), a spend at the address names no wallet, so
the credit would count money the address no longer holds
(`unnamed_spend_at_address`), the block the gap was read at left the
chain (`reading_orphaned`), or a reorg froze the asset's ledger
account (`account_frozen`).

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `expected_gap` | string | Required. The gap as the console showed it; a different gap refuses the credit. |
| `reason` | string | Required. |
| `tx_hash` | string | Optional. The transaction the deposit came in, when the operator found it. Evidence only. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/deposit-gaps/$DEPOSIT_GAP_ID/credit" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "expected_gap": "1",
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The gap was already credited; this is that credit. Headers: `Cache-Control`. |
| `201` | The credit and the adjustment that made it. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The credit was refused; `error.code` is `gap_not_open`, `gap_changed`, `ledger_above_chain`, `unnamed_spend_at_address`, `reading_orphaned` or `account_frozen`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid | The gap, and the `credit_id` of its `wallet.deposit_credited` event. |
| `network_id` | uuid |  |
| `wallet_id` | uuid | The customer address credited, as getWallet reads it. |
| `asset_id` | uuid |  |
| `position` | integer | The block position the address was read at. |
| `block_hash` | string or null |  |
| `chain_balance` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `ledger_balance` | string | Canonical signed plain decimal output. Zero has no sign; non-zero values have no exponent, leading zeroes, or insignificant trailing fractional zeroes. Balance deficits are represented exactly instead of being clamped to zero. |
| `gap` | string | What the adjustment credited, the chain's balance less the ledger's. |
| `posting_id` | uuid |  |
| `audit_event_id` | uuid |  |
| `console_audit_event_id` | uuid |  |
| `by` | string | The person the console's audit event names. |
| `reason` | string |  |
| `tx_hash` | string or null |  |
| `at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "id": "4f0b8d2e-6a71-4c95-8e3d-1b2a9c7f5e60",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "wallet_id": "1080986a-b3b8-458c-a9cb-855f77f0189a",
  "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
  "position": 100,
  "block_hash": "00000000d3545d075f2c4621d3e8df9ea7aeb2ef271094eee25a550d931e8c7e",
  "chain_balance": "0.2505",
  "ledger_balance": "0.25",
  "gap": "0.0005",
  "posting_id": "858c4cab-25c2-57b7-8f1e-5db2888e3043",
  "audit_event_id": "e488ea6b-7273-5348-96b6-b818ba4de5c6",
  "console_audit_event_id": "56b4eabb-9111-57ad-881d-9af4a6b9c10a",
  "by": "owner@example.test",
  "reason": "Received before the address's history was read; checked on mempool.space",
  "tx_hash": "5326e34a58df1073c0c74f7abdce2f8ff21201559b2688b0fae0b390bf856a3e",
  "at": "2026-12-09T07:41:52.554209Z"
}
```

### Review unrequested arrivals {#reviewunrequestedarrivals}

`reviewUnrequestedArrivals` · `GET /api/v1/admin/transactions/{id}/unrequested-arrivals` · scope `admin:chains`

For the operator console. The payment, and what it left undecided at
customer addresses per asset those addresses did not request: the open
incidents holding an undecided arrival of it, what is undecided at
those addresses, any payment's, and the `review` of exactly those
arrivals. `shared_incidents` counts the incidents that also hold
another payment's undecided arrivals and `shared_amount` sums them:
deciding this payment decides those too. An asset with nothing open is
left out.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/transactions/$TRANSACTION_ID/unrequested-arrivals" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The payment's open arrivals, per asset. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `transaction_id` | uuid |  |
| `network_id` | uuid |  |
| `tx_hash` | string |  |
| `arrivals` | object[] | Per asset; empty when the payment left nothing undecided. |
| `arrivals[].asset_id` | uuid |  |
| `arrivals[].symbol` | string |  |
| `arrivals[].incidents` | integer | The open incidents holding an undecided arrival of the payment in the asset. |
| `arrivals[].amount` | string | What is undecided at those addresses, any payment's. |
| `arrivals[].review` | string | A digest of exactly the arrivals undecided there; a decision must still find them. |
| `arrivals[].shared_incidents` | integer | The incidents that also hold another payment's undecided arrivals. |
| `arrivals[].shared_amount` | string | What those other payments left there, decided with this one. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "transaction_id": "3964161a-b33b-5f65-820d-1e524af04a31",
  "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
  "tx_hash": "0xf5f866aab310c3cbb112d3a584a500269d21ab6717db798ce07eccffceca16c7",
  "arrivals": [
    {
      "asset_id": "5ebf5b52-2bfc-5709-b8ea-2eca209448d5",
      "symbol": "USDT",
      "incidents": 1,
      "amount": "30",
      "review": "6a242c65aa9c6f5b",
      "shared_incidents": 0,
      "shared_amount": "0"
    }
  ]
}
```

### Decide unrequested arrivals {#resolveunrequestedarrivals}

`resolveUnrequestedArrivals` · `POST /api/v1/admin/transactions/{id}/unrequested-arrivals` · scope `admin:chains`

For the operator console. Decides every open incident the review lists
for one asset, in one call and all of them or none: `accept` credits
what is undecided at each address to its customer as a payment,
`dismiss` credits nothing.

Send back the asset's `asset_id`, `incidents`, `amount` and `review`
as the review showed them, the `decision`, a `reason`, and the id of
the audit event the console recorded for the person, a few minutes ago
at most, for this transaction, asset, decision, incidents, amount,
review and reason. Once the payment's arrivals are decided, the same
decision returns the first one with `200`, its
`console_audit_event_id` included, and writes nothing. The call is
refused with `409`, deciding nothing: `arrival_changed` when what is
undecided there is not what was reviewed, or when a payment reached one
of the addresses while an accept waited and is still being written or
confirmed (run it again), `arrival_not_open` when
nothing of the payment is open, `asset_not_depositable`,
`arrival_not_in_custody` and `arrival_history_incomplete` when one
address refuses, naming the first customer refused,
`arrivals_exceed_lock_table` when the database's lock table, which
every session shares, is full, and `arrivals_exceed_console` when an
accept would name more than 100,000 arrivals, which the console cannot
wait for.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `asset_id` | uuid | Required. |
| `decision` | enum | Required. One of `accept`, `dismiss`. |
| `incidents` | integer | Required. The asset's incidents as the review showed them. |
| `amount` | string | Required. The asset's amount as the review showed it. |
| `review` | string | Required. |
| `reason` | string | Required. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/transactions/$TRANSACTION_ID/unrequested-arrivals" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "asset_id": "$ASSET_ID",
  "decision": "accept",
  "incidents": 1,
  "amount": "1",
  "review": "$REVIEW",
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The arrivals were already decided; this is that decision. Headers: `Cache-Control`. |
| `201` | The decision. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The decision was refused; `error.code` is `arrival_changed`, `arrival_not_open`, `asset_not_depositable`, `arrival_not_in_custody`, `arrival_history_incomplete`, `arrivals_exceed_lock_table` or `arrivals_exceed_console`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `transaction_id` | uuid |  |
| `network_id` | uuid |  |
| `asset_id` | uuid |  |
| `status` | enum | One of `accepted`, `dismissed`. |
| `incidents` | integer |  |
| `amount` | string | What the decisions credited or covered, together. |
| `by` | string | Who decided; for the console, the person its audit event names. |
| `at` | date-time |  |
| `reason` | string |  |
| `audit_event_id` | uuid |  |
| `console_audit_event_id` | uuid or null | The decision's console audit event; null for one made before the console decided them. |
| `transactions` | integer | The transactions whose effects now name a customer's wallet; 0 for a dismissal. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "transaction_id": "3964161a-b33b-5f65-820d-1e524af04a31",
  "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
  "asset_id": "5ebf5b52-2bfc-5709-b8ea-2eca209448d5",
  "status": "accepted",
  "incidents": 1,
  "amount": "30",
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:52.728657Z",
  "reason": "The customer sent USDT by mistake; credit it",
  "audit_event_id": "3a3885d3-aa28-5e2f-90b7-479fb7d2ac68",
  "console_audit_event_id": "7ff18dda-b351-5a82-b802-96b9ff809b64",
  "transactions": 1
}
```

### List treasury bindings {#listtreasurybindings}

`listTreasuryBindings` · `GET /api/v1/admin/treasury-bindings` · scope `admin:chains`

For the operator console. Each network's bound treasury against the
treasury the seed this process holds derives. A network whose seed
derives another treasury is `halted`: it keeps crediting the customer
addresses it issued, and issues no new one, pays nothing and sweeps
nothing until the seed that derives the bound treasury returns, or
until it is started over and the api restarts. One started over but not
yet restarted is `restart_pending`. A `halted` network, and a bound one
whose node lost the chain it was read on (a reset test network), names
in `start_over` what starting it over removes. `last_rebind` is the newest
re-bind, with what the old treasury held when it was last read: that
money stays there, and only the old seed can move it.

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/treasury-bindings" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | Every bound network. Headers: `Cache-Control`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `networks` | object[] |  |
| `networks[].network_id` | uuid |  |
| `networks[].state` | enum | One of `bound`, `halted`, `restart_pending`. |
| `networks[].bound_address` | string |  |
| `networks[].derived_address` | string or null | What this seed derives instead, when a seed change halted the network; null otherwise. |
| `networks[].last_rebind` | object or null |  |
| `networks[].last_rebind.revision` | integer |  |
| `networks[].last_rebind.previous_address` | string |  |
| `networks[].last_rebind.address` | string |  |
| `networks[].last_rebind.at` | date-time |  |
| `networks[].last_rebind.by` | string | The person the console's audit event names. |
| `networks[].last_rebind.left_behind` | object[] |  |
| `networks[].last_rebind.left_behind[].asset_id` | uuid |  |
| `networks[].last_rebind.left_behind[].amount` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `networks[].last_rebind.left_behind[].position` | integer |  |
| `networks[].last_rebind.left_behind[].read_at` | date-time |  |
| `networks[].start_over` | object or null | What starting the network over removes; null unless it is `halted` or its node lost its chain. |
| `networks[].start_over.reason` | enum | `seed_changed`: this seed derives another treasury than the bound one. `chain_reset`: the node lost the chain the network was read on, as a reset test network does; the binding stays. One of `seed_changed`, `chain_reset`. |
| `networks[].start_over.network_name` | string | The network's name as listNetworks shows it, which the person types back to start the network over. |
| `networks[].start_over.customer_addresses` | integer |  |
| `networks[].start_over.payments` | integer | Payments credited to the network's customer addresses. |
| `networks[].start_over.payouts` | integer |  |
| `networks[].start_over.sweeps` | integer |  |
| `networks[].start_over.in_flight` | integer | Payouts and sweeps not finished; the network cannot start over while there is one. |
| `networks[].start_over.assets` | object[] |  |
| `networks[].start_over.assets[].asset_id` | uuid |  |
| `networks[].start_over.assets[].symbol` | string |  |
| `networks[].start_over.assets[].ledger` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `networks[].start_over.assets[].at_treasury` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `networks[].start_over.assets[].at_customer_addresses` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `networks[].treasury_used_before` | boolean | The bound treasury had activity on chain before Fiatless bound it: if anyone else ever held its seed, a permit or permission they signed can still move its money. A warning; nothing is refused. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "networks": [
    {
      "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "state": "bound",
      "bound_address": "tb1p5cyxnuxmeuwuvkwfem96lqzszd02n6xdcjrs20cac6yqjjwudpxqp3mvzv",
      "derived_address": null,
      "last_rebind": null,
      "start_over": null,
      "treasury_used_before": false
    },
    {
      "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
      "state": "halted",
      "bound_address": "0x9858EfFD232B4033E47d90003D41EC34EcaEda94",
      "derived_address": "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266",
      "last_rebind": null,
      "start_over": {
        "reason": "seed_changed",
        "network_name": "Ethereum Sepolia",
        "customer_addresses": 1,
        "payments": 1,
        "payouts": 2,
        "sweeps": 0,
        "in_flight": 0,
        "assets": [
          {
            "asset_id": "5ebf5b52-2bfc-5709-b8ea-2eca209448d5",
            "symbol": "USDT",
            "ledger": "1000",
            "at_treasury": "1000",
            "at_customer_addresses": "0"
          },
          {
            "asset_id": "e6af77d7-aabc-5c3f-93c2-6fd13ea974c8",
            "symbol": "ETH",
            "ledger": "1.5",
            "at_treasury": "1.5",
            "at_customer_addresses": "0"
          }
        ]
      },
      "treasury_used_before": false
    }
  ]
}
```

### Start a network over {#startnetworkover}

`startNetworkOver` · `POST /api/v1/admin/treasury-bindings/{id}/start-over` · scope `admin:chains`

For the operator console. Removes, in one transaction, every row of a
`halted` network, or of a network whose node lost the chain it was read
on (a reset test network), but its configuration (its listed assets,
runtime identity, treasury binding, the policies set on it and its
address derivation index, so no customer address is issued twice):
customer addresses, payments, payouts and sweeps, the ledger and every
reading. A `halted` network is then bound to the treasury the seed this
process holds derives, recording the binding it replaced and what the
old treasury held; a reset one keeps its binding. It answers
`pending_restart` with the rows each table lost: once the api restarts,
the network scans from its node's head. Coins at the old
treasury and at the old customer addresses stay there; only the old
seed can move them. A removed payout's `external_id` stays taken, so a
retry of it is refused. The integration must create new customer
addresses on this network. Back up the database first.

Refused with `409`, changing nothing, when the network is neither
halted nor reset (`network_not_halted`), `typed_name` is not the network's name as
listNetworks shows it (`typed_name_mismatch`), it is already started over
(`rebind_pending_restart`), a payout or sweep on it is not finished
(`payout_in_flight`), another write held its rows too long
(`network_busy`), or another table still references its rows
(`rows_still_referenced`; the message names the tables whose rows
stay).

Send the `typed_name`, a `reason` and the id of the audit event the
console recorded for the person, a few minutes ago at most, for this
network, name and reason.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `typed_name` | string | Required. The network's name exactly as listNetworks shows it, such as `Ethereum Sepolia`. |
| `reason` | string | Required. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/treasury-bindings/$TREASURY_BINDING_ID/start-over" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "typed_name": "$TYPED_NAME",
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The network started over. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The call was refused; `error.code` is `network_not_halted`, `typed_name_mismatch`, `rebind_pending_restart`, `payout_in_flight`, `network_busy` or `rows_still_referenced`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `network_id` | uuid |  |
| `revision` | integer | The binding's new revision; 0 when a reset test network kept its binding. |
| `previous_address` | string |  |
| `address` | string |  |
| `status` | string | The network runs on its treasury from the node's head once the api restarts. Always `pending_restart`. |
| `left_behind` | object[] |  |
| `left_behind[].asset_id` | uuid |  |
| `left_behind[].amount` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `left_behind[].position` | integer |  |
| `left_behind[].read_at` | date-time |  |
| `removed` | object | How many rows of the network each table lost, by table. |
| `audit_event_id` | uuid |  |
| `console_audit_event_id` | uuid |  |
| `by` | string | The person the console's audit event names. |
| `at` | date-time | When the network started over, its audit event's time. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
  "revision": 1,
  "previous_address": "0x9858EfFD232B4033E47d90003D41EC34EcaEda94",
  "address": "0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266",
  "status": "pending_restart",
  "left_behind": [
    {
      "asset_id": "5ebf5b52-2bfc-5709-b8ea-2eca209448d5",
      "amount": "1000",
      "position": 100,
      "read_at": "2026-12-09T07:41:51.540464Z"
    },
    {
      "asset_id": "e6af77d7-aabc-5c3f-93c2-6fd13ea974c8",
      "amount": "1.5",
      "position": 100,
      "read_at": "2026-12-09T07:41:51.54053Z"
    }
  ],
  "removed": {
    "chain_address_balances": 3,
    "chain_blocks": 2,
    "chain_effects": 3,
    "chain_events": 3,
    "chain_sync_checkpoints": 1,
    "chain_transactions": 3,
    "deposit_wallet_requested_assets": 2,
    "deposit_wallets": 1,
    "evm_account_nonce_states": 1,
    "evm_nonce_allocations": 2,
    "evm_nonce_consumption_proofs": 2,
    "late_work_transactions": 3,
    "ledger_account_balances": 2,
    "ledger_accounts": 2,
    "ledger_chain_transaction_roles": 1,
    "ledger_postings": 2,
    "outbound_reconciliation_cases": 2,
    "signed_transaction_intents": 2,
    "treasury_funding_gates": 2,
    "treasury_posted_balances": 2,
    "unrequested_arrival_incidents": 1,
    "unrequested_arrival_payments": 1,
    "unswept_deposit_credits": 1,
    "wallet_movements": 3,
    "wallets": 1,
    "withdrawal_reservations": 4,
    "withdrawals": 2
  },
  "audit_event_id": "b1731145-6e04-5c54-99b3-e309b5128283",
  "console_audit_event_id": "7cfe7005-e180-53c2-8bab-d3413d1a5b08",
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:54.90021Z"
}
```

## Payouts

Payouts only a person can end, and the payouts that wait for a person's approval.

### Fail an unpayable payout {#failpayout}

`failPayout` · `POST /api/v1/admin/payouts/{id}/fail` · scope `admin:chains`

For the operator console. Ends a queued payout that can never be paid:
one its lane set aside after the same failure five times in a row, such
as one of a token no longer enabled for payouts, or one queued for
more than an hour, such as an XRPL payout whose issuer cannot be read.
The payout fails with `failed_by_operator`, its amount and fee are
available again, and `payout.failed` is sent. Nothing is sent to
the chain.

The call is refused with `409` unless the payout is queued
(`payout_not_queued`), its lane set it aside or it was queued more than
an hour ago (`payout_still_in_its_lane`), and nothing it signed can
still land (`signed_send_may_land`): a Tron, Solana or XRPL transaction
it signed must be proven absent on the chain, past its expiry, and one
that signed a Bitcoin or EVM transaction is never failed here. While a
point-in-time recovery is open it is also refused until the recovery
shows the old database did not pay the payout: `recovery_not_settled`
while the payout's network has not been read past the recovery's first
minutes (and on Solana 151 blocks, on XRPL 21 ledgers, made after
them) or holds an
undecided transfer, on an EVM or Bitcoin network until its payout lane
has read that no send of the old database is still pending, on EVM also
while that lane sees a treasury transaction pending since the recovery
opened that has not landed, or while the database
changed and no recovery is open yet, and `transfer_pays_this_payout`
when such a transfer pays it exactly, which `recovery-match-payout`
settles instead.

Send a `reason` and the id of the audit event the console recorded for
the person, a few minutes ago at most, for this payout and reason.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `reason` | string | Required. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/payouts/$PAYOUT_ID/fail" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The failure; getPayout reads the payout itself. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The call was refused; `error.code` is `payout_not_queued`, `payout_still_in_its_lane`, `signed_send_may_land`, `recovery_not_settled` or `transfer_pays_this_payout`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `payout_id` | uuid |  |
| `network_id` | uuid |  |
| `set_aside` | boolean | Its lane had set it aside; otherwise it was requested more than an hour ago. |
| `released_holds` | integer | The holds given back. A payout that never signed holds none. |
| `audit_event_id` | uuid |  |
| `console_audit_event_id` | uuid |  |
| `by` | string | The person the console's audit event names. |
| `at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "payout_id": "76995b39-c913-5b8e-846f-f41f298ff767",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "set_aside": true,
  "released_holds": 0,
  "audit_event_id": "aeb18262-47b9-5b11-a268-255e602e0d2b",
  "console_audit_event_id": "eb475d85-4ee9-5c82-a012-40793389782a",
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:53.060263Z"
}
```

### Release a held payout {#releaserepeatedpayout}

`releaseRepeatedPayout` · `POST /api/v1/admin/payouts/{id}/release` · scope `admin:chains`

For the operator console. A queued payout waits as `needs_operator`
while a treasury transfer the gateway did not send moved exactly its
amount of its asset to its destination: it may already be paid. Once a
person has checked on chain that the transfer paid something else,
this sends the payout: its lane claims it on its next tick. A gas
top-up held the same way is released alike. Each transfer it is
released from is named in `transactions`; one that pays it exactly
later holds it again.

Refused with `409` unless the payout is queued and such a transfer
holds it (`payout_not_held_by_an_outflow`). Send a `reason` and the id
of the audit event the console recorded for the person, a few minutes
ago at most, for this payout and reason; each event releases once.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `reason` | string | Required. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/payouts/$PAYOUT_ID/release" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The release; getPayout reads the payout itself. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The call was refused; `error.code` is `payout_not_held_by_an_outflow`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `payout_id` | uuid |  |
| `network_id` | uuid |  |
| `transactions` | string[] | The hashes of the transfers the payout is released from. |
| `audit_event_id` | uuid |  |
| `console_audit_event_id` | uuid |  |
| `by` | string | The person the console's audit event names. |
| `at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "payout_id": "10e5f402-68af-5519-aacb-4ac6ae1b4280",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "transactions": [
    "06e669837f9ad9b1fd399927621a6ff28c0d7160d6b1aae094600312b7158909"
  ],
  "audit_event_id": "ef693a38-5aed-50fa-9cfc-b7b0f0a10ee7",
  "console_audit_event_id": "f8d2e834-8838-5f8d-bb53-f83b2b8c53ba",
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:53.197666Z"
}
```

### Read the send hold {#getpayoutsends}

`getPayoutSends` · `GET /api/v1/admin/payout-sends` · scope `admin:chains`

Whether an operator holds every send, for a planned backup or a drill,
and the payouts queued and being signed now. While sends are held no
lane claims a payout, a sweep, a gas top-up or a Bitcoin consolidation;
payout requests still queue, and a payout already being signed finishes
its send. getPayout names the wait `network_unavailable`.

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/payout-sends" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The hold. Headers: `Cache-Control`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `held` | boolean |  |
| `reason` | string or null | Why the sends are held; null while they are not. |
| `by` | string or null | The person who held them; null while they are not held. |
| `at` | date-time or null | When they were held; null while they are not. |
| `queued` | integer | Payouts, sweeps and gas top-ups queued now, on every network. |
| `signing` | integer | Those being signed now; each finishes its send under a hold. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "held": false,
  "reason": null,
  "by": null,
  "at": null,
  "queued": 3,
  "signing": 0
}
```

### Hold or release sends {#setpayoutsends}

`setPayoutSends` · `POST /api/v1/admin/payout-sends` · scope `admin:chains`

For the operator console. `held: true` holds every send on every
network from the lanes' next claim; `false` releases them, and each
lane claims its queued payouts on its next tick. A backup taken under
the hold restores with it.

Refused with `409` when sends are already held
(`payout_sends_already_held`) or not held (`payout_sends_not_held`).
Send a `reason` and the id of the audit event the console recorded for
the person, a few minutes ago at most, with these very values; each
event changes the hold once.

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `held` | boolean | Required. `true` holds every send, `false` releases them. |
| `reason` | string | Required. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/payout-sends" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "held": false,
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The hold now. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `409` | The call was refused; `error.code` is `payout_sends_already_held` or `payout_sends_not_held`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `held` | boolean |  |
| `reason` | string or null | Why the sends are held; null while they are not. |
| `by` | string or null | The person who held them; null while they are not held. |
| `at` | date-time or null | When they were held; null while they are not. |
| `queued` | integer | Payouts, sweeps and gas top-ups queued now, on every network. |
| `signing` | integer | Those being signed now; each finishes its send under a hold. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "held": true,
  "reason": "Treasury key rotation in progress",
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:53.824712Z",
  "queued": 3,
  "signing": 0
}
```

### Close a payout's case {#resolvecase}

`resolveCase` · `POST /api/v1/admin/cases/{id}/resolve` · scope `admin:chains`

For the operator console. Closes a payout's, a sweep's or a gas
top-up's reconciliation case that automation handed to a person, once
they have checked the chain: `resolved` when its transaction is on
chain, `cancelled` when it will not land, with a `code` naming what
they found. It moves no money: the lane still settles the payout from
what the chain shows. Resolving it again the same way answers the
first resolution.

Refused with `409` while automation still owns the case
(`case_not_awaiting_operator`) or once it was closed another way
(`case_resolved_differently`). Send a `reason` and the id of the audit
event the console recorded for the person, a few minutes ago at most,
with this outcome, code and reason.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `outcome` | enum | Required. `resolved` when the transaction is on chain, `cancelled` when it will not land. One of `resolved`, `cancelled`. |
| `code` | string | Required. What the person found, as a short code, for example `confirmed_on_chain`. |
| `reason` | string | Required. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/cases/$CASE_ID/resolve" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "outcome": "resolved",
  "code": "$CODE",
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The case, closed. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The call was refused; `error.code` is `case_not_awaiting_operator` or `case_resolved_differently`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `case_id` | uuid |  |
| `network_id` | uuid |  |
| `payout_id` | uuid | The payout, sweep or gas top-up the case was about. |
| `status` | enum | One of `resolved`, `cancelled`. |
| `code` | string |  |
| `audit_event_id` | uuid |  |
| `console_audit_event_id` | uuid |  |
| `by` | string | The person the console's audit event names. |
| `at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "case_id": "8372277e-29fb-5942-8f05-a3494a1b8d2d",
  "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
  "payout_id": "a386b2a5-eaa1-563b-9988-ba8c4ea9350a",
  "status": "resolved",
  "code": "seen_on_explorer",
  "audit_event_id": "86bd5949-358c-56e1-aa6f-1e78cf797bda",
  "console_audit_event_id": "5f2c142d-b9aa-5a3d-a6a1-bc8633e3cf36",
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:53.543659Z"
}
```

### Read the payout approval {#getpayoutapproval}

`getPayoutApproval` · `GET /api/v1/admin/payout-approval` · scope `admin:chains`

How the install starts each payout. `off` queues every payout.
`auto`, the shipped mode, queues a payout only while it stays within
every limit, priced at its asset's fresh USD rate; one that would pass a
limit, or whose asset has no fresh USD rate, waits as `needs_approval`
with the limit in `approval_reason` until an operator approves or
rejects it. `manual` holds every payout. Nothing is refused for a
limit. The limits count the payouts that went out without approval:
one destination address's USD over the last 24 hours, the install's
USD and count over the last hour and the last 24 hours, and the USD of
the payouts to addresses new to the install over the last 24 hours. A
sweep or a gas top-up never counts. An address is new until an
operator approved a payout to it, or until a payout to it confirmed
`known_after_days` ago; one held for that waits with an
`approval_reason` that starts `new address`. `auto` also holds a payout
whose coin's price sources were set in the last 24 hours, and one
whose fresh rate is more than 25% below the highest rate the coin's
payouts of a dollar or more were valued at in the last 24 hours.

`defaults` is `true` until an operator first saves the settings. With
`rates_enabled` `false` no USD rate is collected, so `auto` holds every
payout.

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/payout-approval" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The mode and the limits. Headers: `Cache-Control`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `mode` | enum | `off` queues every payout; `auto` holds one over a limit (the budget of addresses new to the install among them), with no fresh USD rate, of a coin whose price sources changed in the last 24 hours, or at a rate more than 25% below the coin's recent payouts; `manual` holds every payout. One of `off`, `auto`, `manual`. |
| `destination_24h_usd` | string | The most one destination address receives without approval over the last 24 hours, in USD. |
| `install_hour_usd` | string | The most the install pays out without approval over the last hour, in USD. |
| `install_day_usd` | string | The most the install pays out without approval over the last 24 hours, in USD. |
| `install_hour_payouts` | integer | The most payouts the install starts without approval over the last hour. |
| `install_day_payouts` | integer | The most payouts the install starts without approval over the last 24 hours. |
| `new_destinations_24h_usd` | string | The most the install pays without approval to addresses new to it over the last 24 hours, in USD, so small payouts cannot make an address known. |
| `known_after_days` | integer | The days after a payout to an address confirmed before the address is known; an operator's approval of a payout to it makes it known at once. |
| `defaults` | boolean | Nobody has saved the settings yet, so the shipped mode and limits stand. |
| `rates_enabled` | boolean | Whether the install collects USD rates (RATES_ENABLED); without them `auto` holds every payout. |
| `by` | string or null | The person who last saved the settings; null while the shipped ones stand. |
| `at` | date-time or null |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "mode": "off",
  "destination_24h_usd": "5000",
  "install_hour_usd": "10000",
  "install_day_usd": "25000",
  "install_hour_payouts": 60,
  "install_day_payouts": 500,
  "new_destinations_24h_usd": "1000",
  "known_after_days": 3,
  "defaults": true,
  "rates_enabled": true,
  "by": null,
  "at": null
}
```

### Set the payout approval {#setpayoutapproval}

`setPayoutApproval` · `POST /api/v1/admin/payout-approval` · scope `admin:chains`

For the operator console. Sets the mode and every limit at once, with
an audit event naming the person; the next payout's create reads
them. A payout already waiting keeps waiting until an operator decides
it.

Send a `reason` and the id of the audit event the console recorded for
the person, a few minutes ago at most, with these very values; each
event sets the settings once.

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `mode` | enum | Required. `off` queues every payout; `auto` holds one over a limit (the budget of addresses new to the install among them), with no fresh USD rate, of a coin whose price sources changed in the last 24 hours, or at a rate more than 25% below the coin's recent payouts; `manual` holds every payout. One of `off`, `auto`, `manual`. |
| `destination_24h_usd` | string | Required. USD above 0 and below 10^15, in cents at most. |
| `install_hour_usd` | string | Required. |
| `install_day_usd` | string | Required. |
| `install_hour_payouts` | integer | Required. |
| `install_day_payouts` | integer | Required. |
| `new_destinations_24h_usd` | string | Required. |
| `known_after_days` | integer | Required. |
| `reason` | string | Required. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, with these values, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/payout-approval" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "mode": "off",
  "destination_24h_usd": "$DESTINATION_24H_USD",
  "install_hour_usd": "$INSTALL_HOUR_USD",
  "install_day_usd": "$INSTALL_DAY_USD",
  "install_hour_payouts": 1,
  "install_day_payouts": 1,
  "new_destinations_24h_usd": "$NEW_DESTINATIONS_24H_USD",
  "known_after_days": 1,
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The mode and the limits now. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `mode` | enum | `off` queues every payout; `auto` holds one over a limit (the budget of addresses new to the install among them), with no fresh USD rate, of a coin whose price sources changed in the last 24 hours, or at a rate more than 25% below the coin's recent payouts; `manual` holds every payout. One of `off`, `auto`, `manual`. |
| `destination_24h_usd` | string | The most one destination address receives without approval over the last 24 hours, in USD. |
| `install_hour_usd` | string | The most the install pays out without approval over the last hour, in USD. |
| `install_day_usd` | string | The most the install pays out without approval over the last 24 hours, in USD. |
| `install_hour_payouts` | integer | The most payouts the install starts without approval over the last hour. |
| `install_day_payouts` | integer | The most payouts the install starts without approval over the last 24 hours. |
| `new_destinations_24h_usd` | string | The most the install pays without approval to addresses new to it over the last 24 hours, in USD, so small payouts cannot make an address known. |
| `known_after_days` | integer | The days after a payout to an address confirmed before the address is known; an operator's approval of a payout to it makes it known at once. |
| `defaults` | boolean | Nobody has saved the settings yet, so the shipped mode and limits stand. |
| `rates_enabled` | boolean | Whether the install collects USD rates (RATES_ENABLED); without them `auto` holds every payout. |
| `by` | string or null | The person who last saved the settings; null while the shipped ones stand. |
| `at` | date-time or null |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "mode": "manual",
  "destination_24h_usd": "5000",
  "install_hour_usd": "10000",
  "install_day_usd": "25000",
  "install_hour_payouts": 60,
  "install_day_payouts": 500,
  "new_destinations_24h_usd": "1000",
  "known_after_days": 3,
  "defaults": false,
  "rates_enabled": true,
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:52.818269Z"
}
```

### Approve a payout {#approvepayout}

`approvePayout` · `POST /api/v1/admin/payouts/{id}/approve` · scope `admin:chains`

For the operator console. Queues a payout that waits as
`needs_approval`: its lane sends it like any queued payout, the
merchant gets `payout.queued`, and getPayout keeps its
`approval_reason`. The person stays on the payout as who approved it.

Refused with `409` unless the payout waits for approval
(`payout_not_awaiting_approval`), and while a restored database's
recovery is open (`recovery_open`), since the restored database may
not show an approval the lost one made. Send a `reason` and the id of
the audit event the console recorded for the person, a few minutes ago
at most, for this payout and reason.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `reason` | string | Required. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/payouts/$PAYOUT_ID/approve" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The decision; getPayout reads the payout itself. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The call was refused; `error.code` is `payout_not_awaiting_approval` or `recovery_open`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `payout_id` | uuid |  |
| `status` | enum | `queued` once approved, `failed` with `rejected_by_operator` once rejected. One of `queued`, `failed`. |
| `audit_event_id` | uuid |  |
| `console_audit_event_id` | uuid |  |
| `by` | string | The person the console's audit event names. |
| `at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "payout_id": "ecac1b9d-5ba0-533b-a7b4-4ec70a0228c8",
  "status": "queued",
  "audit_event_id": "517eee7d-1f3e-5c1a-9416-f8a74c021c0e",
  "console_audit_event_id": "79510657-703f-56d9-8274-8aa179e3dfd6",
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:52.907225Z"
}
```

### Reject a payout {#rejectpayout}

`rejectPayout` · `POST /api/v1/admin/payouts/{id}/reject` · scope `admin:chains`

For the operator console. Fails a payout that waits as
`needs_approval` with `rejected_by_operator`, and the merchant gets
`payout.failed`. It never signed, so nothing is sent and nothing it
held stays held.

Refused as approvePayout is. Send a `reason` and the id of the audit
event the console recorded for the person, a few minutes ago at most,
for this payout and reason.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `reason` | string | Required. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/payouts/$PAYOUT_ID/reject" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The decision; getPayout reads the payout itself. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The call was refused; `error.code` is `payout_not_awaiting_approval` or `recovery_open`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `payout_id` | uuid |  |
| `status` | enum | `queued` once approved, `failed` with `rejected_by_operator` once rejected. One of `queued`, `failed`. |
| `audit_event_id` | uuid |  |
| `console_audit_event_id` | uuid |  |
| `by` | string | The person the console's audit event names. |
| `at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "payout_id": "3ecf19c9-c944-5439-b2e8-1c812c4aa265",
  "status": "failed",
  "audit_event_id": "849eb55a-faf5-5a84-894f-e3facc8eb163",
  "console_audit_event_id": "7b85986d-43a3-5e36-bdd8-dc7d7d79e19b",
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:52.951615Z"
}
```

### Fail consumed-nonce payout {#failconsumednoncepayout}

`failConsumedNoncePayout` · `POST /api/v1/admin/payouts/{id}/fail-consumed-nonce` · scope `admin:chains`

For the operator console. Ends an EVM payout that can never be paid
because another transaction from the treasury took its nonce. The payout
fails with `nonce_consumed_elsewhere`, its amount and fee are available
again, and its reconciliation cases are closed. Nothing is sent.

The call is refused with `409` unless the payout still waits on its
signed transaction (`payout_not_awaiting_its_nonce`), no reconciliation
of it is running (`reconciliation_in_flight`), and the reconciliation
task has proven, at a block the chain has confirmed, that the treasury's
nonce is past the payout's while the payout's own transaction is not on
chain (`nonce_not_proven_consumed`).

Send `consumer_is_not_this_payout: true` only once a person has checked
that the transaction that took the nonce did not pay this payout in its
place, with a `reason` and the id of the audit event the console
recorded for that person, a few minutes ago at most, for this payout,
reason and attestation.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `reason` | string | Required. |
| `consumer_is_not_this_payout` | boolean | Required. A person checked that the transaction that took the nonce is not this payout. Always `true`. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/payouts/$PAYOUT_ID/fail-consumed-nonce" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "reason": "$REASON",
  "consumer_is_not_this_payout": true,
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The failure and the proof it was failed on; getPayout reads the payout itself. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The call was refused; `error.code` is `payout_not_awaiting_its_nonce`, `reconciliation_in_flight` or `nonce_not_proven_consumed`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `payout_id` | uuid |  |
| `network_id` | uuid |  |
| `tx_hash` | string | The payout's own transaction, which never reached the chain. |
| `nonce` | string | The payout's nonce. |
| `proof_block_position` | integer | The confirmed block the treasury's nonce was read at. |
| `proof_block_hash` | string |  |
| `account_nonce` | string | The treasury's nonce at that block, past the payout's. |
| `released_holds` | integer | The holds given back, the amount's and the fee's. |
| `audit_event_id` | uuid |  |
| `console_audit_event_id` | uuid |  |
| `by` | string | The person the console's audit event names. |
| `at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "payout_id": "93510f37-e17c-5176-93f2-6c616d3402a7",
  "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
  "tx_hash": "0x41b89e5512122b0a9580e298fdbeb3fa5167dadf024c2d8b7b6a7216a79f5031",
  "nonce": "7",
  "proof_block_position": 50,
  "proof_block_hash": "0x5939df2b911ce0d9d1be10e40901954ba8981e4f6b32af8e9f0959206c7223c3",
  "account_nonce": "9",
  "released_holds": 2,
  "audit_event_id": "15086f0e-4499-5c2c-b053-c5a71cbea193",
  "console_audit_event_id": "c2535e5c-7750-5a0b-9fcd-d3d668f7bdad",
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:53.379867Z"
}
```

### Estimate payout fee {#estimatepayoutfee}

`estimatePayoutFee` · `GET /api/v1/admin/payouts/fee-estimate` · scope `admin:chains`

For the operator console's New payout form, before a payout is
created. `fee` is what a payout of `amount` of the asset to
`destination` would pay its network now, priced by the network's
payout lane as its send prices it, as a dry run: EVM asks the node to
run the transfer from the treasury and pays the base fee and the
policy's tip, Tron simulates a token's energy and adds the bandwidth,
Bitcoin multiplies the node's fee rate by the payout's size with one
treasury coin, XRPL and Solana take their fixed fee, and Solana adds
the rent of a token account the payout opens. Nothing is signed, held
or written. `fee` is `null` when the node did not price it now.

`reserve` is the most one such payout holds of the network's native
asset for its fee, with the balance the treasury must keep, and
`needs` is what the treasury needs of the native asset for the payout
now: `reserve`, plus the amount for a payout of the native asset.
`has` is what the treasury holds of the native asset at its latest
reading, less what payouts in flight hold of it; `null` until something
has read the treasury. `payable` is the asset's `payable` from
`getTreasury`. All but `payable` are in the native asset's units.

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `asset` | uuid | Required. The asset's `id`. |
| `destination` | string | Required. The destination address, as a payout takes it. |
| `amount` | string | Required. A decimal string greater than zero. Trailing zeroes are accepted, as in `125.500000`, and dropped: the payout stores and returns `125.5`. JSON numbers and exponent notation are refused. |
| `fee_policy` | enum | Optional. An EVM payout's `fee_policy`; `normal` when left out. One of `slow`, `normal`, `fast`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/payouts/fee-estimate?asset=$ASSET&destination=$DESTINATION&amount=$AMOUNT" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The payout's expected fee and what the treasury needs for it. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `422` | No payout lane runs the asset's network in this process. The code is `asset_unavailable`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `network_id` | uuid |  |
| `native_symbol` | string | The native asset's symbol, which `fee`, `reserve`, `needs` and `has` are in. |
| `fee` | string or null | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `reserve` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `payable` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `needs` | string | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |
| `has` | string or null | Canonical non-negative plain decimal output with no exponent, sign, leading zeroes, or insignificant trailing fractional zeroes. Thus an accepted input `125.500000` is returned and idempotently stored as `125.5`. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "native_symbol": "BTC",
  "fee": "0.00000288",
  "reserve": "0.0007833",
  "payable": "0.499435",
  "needs": "0.1007833",
  "has": "0.55"
}
```

## Sweeping

Sweep policies, each network's Auto sweep, Sweep now and each network's sweeps.

### Sweep now {#sweepnow}

`sweepNow` · `POST /api/v1/sweeps/sessions` · scope `admin:sweep`

Plans the network's sweeps now instead of at Auto sweep's next pass,
past its switch and interval, never past the rule that sweeps only
customer addresses fresh at creation. Answers the sweeps and gas
top-ups it queued, and for each reason how many customer addresses'
assets it queued nothing for, among them `below_minimum`,
`used_before_fiatless`, `not_checked_yet`, `in_flight`, `set_aside`,
`token_refused`, `treasury_refuses`, `fee_above_cap` and `waiting`
(the node, the scanner, the network's native funds or a failed sweep's
quiet period; a later pass asks again). A Bitcoin network answers its
consolidation run, opened now or already open, and no reasons.

Refused with `409`, queueing nothing, when no sweep lane runs for the
network in this process (`lane_disabled`).

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `network_id` | uuid | Required. |

```sh
curl -sS "$FIATLESS_URL/api/v1/sweeps/sessions" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "network_id": "$NETWORK_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | What the pass queued, and why the rest queued nothing. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | Nothing was queued; `error.code` says why. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `network_id` | uuid |  |
| `queued` | uuid[] | The sweeps and gas top-ups the pass queued; on Bitcoin, the open consolidation run. |
| `reasons` | object[] | Why the pass queued nothing for the rest, the reason naming the most customer addresses' assets first. |
| `reasons[].reason` | string | A code; a reason the operation's description does not list yet is a later planner's. |
| `reasons[].count` | integer | How many customer addresses' assets it names. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "queued": [
    "1fd71e56-3b94-5dc0-9162-2f44ebbe5498"
  ],
  "reasons": []
}
```

### List sweeps {#listsweeps}

`listSweeps` · `GET /api/v1/sweeps` · scope `admin:sweep`

The network's 50 newest sweeps, gas top-ups and Bitcoin consolidation
runs, newest first. A pass that queued nothing leaves no row.

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `network_id` | uuid | Required. The network's `id`; an unknown one answers `400` with `error.field`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/sweeps?network_id=$NETWORK_ID" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The network's newest sweeps. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `network_id` | uuid |  |
| `sweeps` | object[] |  |
| `sweeps[].id` | uuid |  |
| `sweeps[].network_id` | uuid |  |
| `sweeps[].kind` | enum | A sweep moves a customer address's asset to the treasury; a gas top-up sends the treasury's native coin to a customer address so its token sweep can pay its fee; a consolidation is a Bitcoin run gathering the customer addresses' coins. One of `sweep`, `gas_top_up`, `consolidation`. |
| `sweeps[].asset_id` | uuid |  |
| `sweeps[].asset_key` | string |  |
| `sweeps[].symbol` | string |  |
| `sweeps[].source_address` | string or null | The customer address a sweep leaves; null for a gas top-up and a consolidation. |
| `sweeps[].destination_address` | string | The treasury, or for a gas top-up the customer address. |
| `sweeps[].amount` | string or null | In the asset's units; a consolidation's is null until it is signed. |
| `sweeps[].fee` | string or null | The network fee paid, in the network's coin, once known. |
| `sweeps[].status` | string | `queued`, `signing`, `broadcast`, `confirming`, `confirmed` or `failed`; a consolidation is never `confirming`. |
| `sweeps[].tx_hash` | string or null |  |
| `sweeps[].failure_code` | string or null | Why a `failed` one ended. |
| `sweeps[].waiting_code` | string or null | What a `queued` one waits on: `gas_top_up` while its gas top-up has not confirmed, `treasury_funds_insufficient` for a Tron or EVM gas top-up the treasury cannot fund as its lane last read it, else the last wait or retry its lane recorded, as a code. |
| `sweeps[].after_withdrawal_id` | uuid or null | The gas top-up a token sweep waits on. |
| `sweeps[].created_at` | date-time |  |
| `sweeps[].completed_at` | date-time or null |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "sweeps": [
    {
      "id": "1fd71e56-3b94-5dc0-9162-2f44ebbe5498",
      "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
      "kind": "consolidation",
      "asset_id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
      "asset_key": "native",
      "symbol": "BTC",
      "source_address": null,
      "destination_address": "tb1p5cyxnuxmeuwuvkwfem96lqzszd02n6xdcjrs20cac6yqjjwudpxqp3mvzv",
      "amount": null,
      "fee": null,
      "status": "queued",
      "tx_hash": null,
      "failure_code": null,
      "waiting_code": null,
      "after_withdrawal_id": null,
      "created_at": "2026-12-09T07:41:54.103736Z",
      "completed_at": null
    }
  ]
}
```

### List sweep policies {#listsweepassets}

`listSweepAssets` · `GET /api/v1/sweeps/assets` · scope `admin:sweep`

Every asset of the network with its sweep policy, natives first, and
the network's sweeping: whether a sweep lane runs for it here, its Auto
sweep switch, and when a sweep last confirmed on it. A lane that keeps
its native minimum in its own setting shows that minimum where a
policy would be.

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `network_id` | uuid | Required. The network's `id`; an unknown one answers `400` with `error.field`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/sweeps/assets?network_id=$NETWORK_ID" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The network's assets and sweeping. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `network_id` | uuid |  |
| `lane_enabled` | boolean | A sweep lane runs for this network in this process. |
| `lane_reason` | string or null | Why this process left the network's sweep lane out, when it did for a reason (no wallet-history lane runs); null otherwise. |
| `auto_sweep` | boolean | The network's Auto sweep switch. |
| `payouts_need_auto_sweep` | boolean | Payouts run here and spend only the treasury, which only sweeps fill: with Auto sweep off, deposits never reach it. |
| `interval_minutes` | integer or null | Auto sweep's pace in minutes; null opens a pass on every tick of the lane. |
| `opens_now` | boolean | Sweep now can open a session here. |
| `last_sweep_at` | date-time or null | When a sweep last settled on this network. |
| `assets` | object[] |  |
| `assets[].id` | uuid | The asset's `id`. |
| `assets[].asset_key` | string |  |
| `assets[].standard` | string |  |
| `assets[].symbol` | string |  |
| `assets[].name` | string |  |
| `assets[].state` | string | The asset's state on the network. |
| `assets[].sweep_enabled` | boolean |  |
| `assets[].minimum_sweep_amount` | string or null | The least balance an address must hold to be swept, in asset units; null with no policy. |
| `assets[].retain_amount` | string or null | What a sweep leaves at the address, in asset units; null with no policy. |
| `assets[].source` | enum or null | `set` by a person, `default` by the network; null with no minimum. One of `set`, `default`, `null`. |
| `assets[].declined` | boolean | A person stopped its sweeping, so the network's default leaves it alone. |
| `assets[].updated_at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "lane_enabled": true,
  "lane_reason": null,
  "auto_sweep": true,
  "payouts_need_auto_sweep": true,
  "interval_minutes": null,
  "opens_now": true,
  "last_sweep_at": null,
  "assets": [
    {
      "id": "88ff7129-30fb-5f41-ae6b-f6d93eea1bc9",
      "asset_key": "native",
      "standard": "native",
      "symbol": "BTC",
      "name": "Bitcoin",
      "state": "active",
      "sweep_enabled": true,
      "minimum_sweep_amount": "0.0001",
      "retain_amount": "0",
      "source": "default",
      "declined": false,
      "updated_at": "2026-12-09T07:41:51.294482Z"
    }
  ]
}
```

### Set a sweep policy {#setsweeppolicy}

`setSweepPolicy` · `POST /api/v1/sweeps/assets/{asset_id}` · scope `admin:sweep`

Sets, changes or removes one asset's sweep policy, with an audit event.
It applies at the lane's next tick. `sweep_enabled: true` needs a
`minimum_sweep_amount`; `retain_amount` defaults to `0`. `false`
removes the policy and takes no amounts.

Refused with `409` when the asset is not active (`asset_not_active`),
a token's network has no native policy yet (`native_policy_required`),
a native policy is removed while its tokens keep theirs
(`token_policies_remain`), or there is no policy to remove
(`no_sweep_policy`).

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `asset_id` | uuid | Required. The asset's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `sweep_enabled` | boolean | Required. `true` sets or changes the policy; `false` removes it. |
| `minimum_sweep_amount` | string | Optional. Required with `sweep_enabled` `true`, refused with `false`; in asset units. |
| `retain_amount` | string | Optional. Refused with `sweep_enabled` `false`; in asset units. Default `0`. |
| `reason` | string | Required. Why; stored with the audit event. |

```sh
curl -sS "$FIATLESS_URL/api/v1/sweeps/assets/$ASSET_ID" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "sweep_enabled": false,
  "reason": "$REASON"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The asset's policy now, with its audit event. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The policy was not changed; `error.code` says why. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `asset_id` | uuid |  |
| `sweep_enabled` | boolean |  |
| `minimum_sweep_amount` | string or null | Null once the policy is removed. |
| `retain_amount` | string or null | Null once the policy is removed. |
| `audit_event_id` | uuid |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "asset_id": "5ebf5b52-2bfc-5709-b8ea-2eca209448d5",
  "sweep_enabled": true,
  "minimum_sweep_amount": "50",
  "retain_amount": "0",
  "audit_event_id": "2ab75c25-07b2-575f-b243-c6e220bd3e88"
}
```

### Switch Auto sweep {#setautosweep}

`setAutoSweep` · `POST /api/v1/sweeps/networks/{network_id}` · scope `admin:sweep`

Turns the network's Auto sweep on or off, with an audit event; the
lane reads it at its next tick. Off keeps every policy and stops only
new sessions. On restores them and writes the network's default policy
for each active asset that has none and that no person declined;
`needs_minimum` lists the assets that still sweep nothing until a
person sets their minimum. Or sets Auto sweep's interval instead:
a pass for an asset opens only once its newest one started that many
minutes ago, 0 clears it, and Sweep now ignores it. Off is refused
(`payouts_need_auto_sweep`) where the network's payouts spend only
what its sweeps bring in (Bitcoin with payouts on).

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `network_id` | uuid | Required. The network's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `enabled` | boolean | Optional. |
| `interval_minutes` | integer | Optional. Auto sweep opens a pass for an asset only once its newest pass started this many minutes ago; 0 opens one on every tick of the lane. Sweep now ignores it. |
| `reason` | string | Required. Why; stored with the audit event. |

```sh
curl -sS "$FIATLESS_URL/api/v1/sweeps/networks/$NETWORK_ID" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "reason": "$REASON"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The network's Auto sweep now. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | Turning Auto sweep off was refused; `error.code` says why. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `network_id` | uuid |  |
| `auto_sweep` | boolean |  |
| `interval_minutes` | integer or null | Auto sweep's pace in minutes; null opens a pass on every tick of the lane. |
| `needs_minimum` | uuid[] | The active assets that sweep nothing until a person sets their minimum. |
| `audit_event_id` | uuid |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "auto_sweep": true,
  "interval_minutes": 360,
  "needs_minimum": [],
  "audit_event_id": "41f33634-1c00-5189-985c-3de8eb68ba8f"
}
```

## Networks

Adding an EVM network, a network's confirmation count and payout fee limits, and listing a token.

### Clear a scanner halt {#clearnetworkhalt}

`clearNetworkHalt` · `POST /api/v1/admin/networks/{network_id}/clear-halt` · scope `admin:chains`

For the operator console. Returns a network whose scanner halted to
service: its next claim reads the block it stopped at again, and halts
again if what stopped it is still there. Payouts resume only once the
scanner reads a fresh head. A network halted because its seed derives
another treasury is started over instead (startNetworkOver).

Refused with `409` when the network's scanner is not halted
(`network_not_halted`) or a scanner still holds it
(`scanner_lease_held`). Send a `reason` and the id of the audit event
the console recorded for the person, a few minutes ago at most, for
this network and reason; each event clears once.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `network_id` | uuid | Required. The network's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `reason` | string | Required. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/networks/$NETWORK_ID/clear-halt" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The halt it cleared. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The call was refused; `error.code` is `network_not_halted` or `scanner_lease_held`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `network_id` | uuid |  |
| `halted_at` | date-time | When the scanner halted. |
| `halt_reason` | string | Why it halted, as the network's page showed it. |
| `audit_event_id` | uuid |  |
| `console_audit_event_id` | uuid |  |
| `by` | string | The person the console's audit event names. |
| `at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "halted_at": "2026-12-09T07:37:54.632781Z",
  "halt_reason": "parent hash mismatch at block 101 deeper than the followed reorg depth",
  "audit_event_id": "ab50dcb5-1fbf-5818-b510-d9c29c585eb3",
  "console_audit_event_id": "124e6a61-1d15-53bb-ba01-40060b9f9fd9",
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:54.644491Z"
}
```

### Switch a token capability {#setassetcapability}

`setAssetCapability` · `POST /api/v1/admin/assets/{asset_id}/capability` · scope `admin:chains`

For the operator console. Switches one of an active token's
capabilities. Deposits off: no new customer address may ask for it;
one that asked for it keeps taking it, and one that takes every asset
keeps taking it only if it already received it, so what such an
address holds is still swept; a payment of it to any other address
waits as an unrequested arrival. Payouts off: a payout of it is
refused with `asset_unavailable`, and one already queued waits as
`needs_operator` until payouts are on again or it is failed. The
network's own coin pays every fee there, so its deposits and payouts
stay on; hold every payout with setPayoutSends instead.

Refused with `409` when the asset is not active (`asset_not_active`),
is its network's own coin (`native_asset`), already stands so
(`capability_unchanged`), or, turning payouts off, while a payout of
it is being signed (`payout_signing`). Send a `reason` and the id of
the audit event the console recorded for the person, a few minutes
ago at most, with these very values; each event changes it once.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `asset_id` | uuid | Required. The asset's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `capability` | enum | Required. One of `deposit`, `payout`. |
| `enabled` | boolean | Required. |
| `reason` | string | Required. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/assets/$ASSET_ID/capability" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "capability": "deposit",
  "enabled": false,
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The asset's capabilities now. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The call was refused; `error.code` is `asset_not_active`, `native_asset`, `capability_unchanged` or `payout_signing`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `asset_id` | uuid |  |
| `network_id` | uuid |  |
| `deposit` | boolean |  |
| `payout` | boolean |  |
| `audit_event_id` | uuid |  |
| `console_audit_event_id` | uuid |  |
| `by` | string | The person the console's audit event names. |
| `at` | date-time |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "asset_id": "2d75d82c-7765-51fa-8c11-98038bbf6187",
  "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
  "deposit": true,
  "payout": false,
  "audit_event_id": "c15f53a3-f116-544b-b7ca-1e7a31fbe09e",
  "console_audit_event_id": "d4933784-1e9e-5d38-a4a5-e9a9703647ef",
  "by": "owner@example.test",
  "at": "2026-12-09T07:41:54.590249Z"
}
```

### List known EVM chains {#listknownevmchains}

`listKnownEVMChains` · `GET /api/v1/networks/evm/available` · scope `admin:chains`

The public EVM chain list from chainid.network, read at most once an
hour, to fill in the Add EVM network form.

```sh
curl -sS "$FIATLESS_URL/api/v1/networks/evm/available" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The known chains. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `chains` | object[] or null |  |
| `chains[].name` | string |  |
| `chains[].chain` | string |  |
| `chains[].chain_id` | integer |  |
| `chains[].native_currency` | object |  |
| `chains[].native_currency.name` | string |  |
| `chains[].native_currency.symbol` | string |  |
| `chains[].native_currency.decimals` | integer |  |
| `chains[].slip44` | integer |  |
| `chains[].rpcs` | object[] or null |  |
| `chains[].rpcs[].url` | string |  |
| `chains[].rpcs[].variables` | string[] or null | The `${NAME}` placeholders in `url`. |
| `chains[].explorers` | string[] or null |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "chains": [
    {
      "name": "Base Sepolia Testnet",
      "chain": "ETH",
      "chain_id": 84532,
      "native_currency": {
        "name": "Sepolia Ether",
        "symbol": "ETH",
        "decimals": 18
      },
      "slip44": 1,
      "rpcs": [
        {
          "url": "https://sepolia.base.org",
          "variables": null
        },
        {
          "url": "https://base-sepolia-rpc.publicnode.com",
          "variables": null
        },
        {
          "url": "wss://base-sepolia-rpc.publicnode.com",
          "variables": null
        },
        {
          "url": "https://base-sepolia-rpc.blockreq.com/v1/rpc/public",
          "variables": null
        }
      ],
      "explorers": [
        "https://sepolia.basescan.org",
        "https://base-sepolia.blockscout.com"
      ]
    }
  ]
}
```

### Add an EVM network {#addevmnetwork}

`addEVMNetwork` · `POST /api/v1/networks` · scope `admin:chains`

Stages an EVM network and its native coin, with an audit event, after
the chosen node profile reports the chain id.
Nothing runs until the next restart, which admits every staged network
or refuses to start. The request names signer and node profiles from
the install's settings, never a secret.

Refused with `409` when the network conflicts with one already staged
or the most networks a restart admits are staged.

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `name` | string | Required. Trimmed. Control, format, line separator and replacement (U+FFFD) characters are refused. |
| `symbol` | string | Required. Trimmed. Control, format, line separator and replacement (U+FFFD) characters are refused. |
| `chain_id` | integer | Required. Not a built-in Ethereum or BSC chain id. |
| `explorer_url` | string | Optional. Empty, or a credential-free `https` URL with an ASCII host name, an internationalized one in its `xn--` form; one without `{{tx_id}}` gets `/tx/{{tx_id}}` appended. Control, format, line separator and replacement (U+FFFD) characters are refused. |
| `native_name` | string | Required. Trimmed. Control, format, line separator and replacement (U+FFFD) characters are refused. |
| `native_symbol` | string | Required. Trimmed. Control, format, line separator and replacement (U+FFFD) characters are refused. |
| `native_decimals` | integer | Required. Always `18`. |
| `slip44` | integer | Required. The coin type the network's keys derive under. |
| `signer_profile` | string | Required. A signer profile the install's settings name. |
| `node_profile` | string | Required. A node profile the install's settings name; it must report `chain_id`. |
| `maximum_gas_limit` | integer | Required. The most gas one payout or sweep transfer may sign. |
| `maximum_fee_per_gas_atomic` | string | Required. A whole number of the network's native wei, above 0 and at most 2^256 - 1, with no sign or leading zero. |
| `maximum_total_fee_atomic` | string | Required. A whole number of the network's native wei, above 0 and at most 2^256 - 1, with no sign or leading zero. |

```sh
curl -sS "$FIATLESS_URL/api/v1/networks" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "name": "$NAME",
  "symbol": "$SYMBOL",
  "chain_id": 1,
  "native_name": "$NATIVE_NAME",
  "native_symbol": "$NATIVE_SYMBOL",
  "native_decimals": 18,
  "slip44": 0,
  "signer_profile": "$SIGNER_PROFILE",
  "node_profile": "$NODE_PROFILE",
  "maximum_gas_limit": 1,
  "maximum_fee_per_gas_atomic": "50000000000",
  "maximum_total_fee_atomic": "50000000000"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `202` | Staged; it runs after the next restart. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `409` | The state refuses the call; `message` says why. The code is `resource_conflict`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">202 Accepted</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid | The network's `id`. |
| `status` | string | Always `pending_restart`. |
| `config_digest` | string | The SHA-256 of the network's staged settings, in hex. |

<p class="fl-caption">Example · 202 Accepted</p>

```json
{
  "id": "4d3e3d15-47df-5d29-bb16-eb60ef534a72",
  "status": "pending_restart",
  "config_digest": "911936614b72193d23f89d83f3e473c5388df5d8847a214ed76ba7f94d0d77f2"
}
```

### Set confirmation count {#setconfirmationpolicy}

`setConfirmationPolicy` · `POST /api/v1/networks/{network_id}/confirmation-policy` · scope `admin:chains`

Sets how many confirmations the network needs, with an audit event, as
a new version of its confirmation policy. A higher count also applies
to transactions still confirming; a confirmed one stays confirmed, and
a lower count applies only to later transactions. The count runs from
1 to 1,000; a Bitcoin network needs more than its configured reorg
depth.

Refused with `409` when the network already needs that count.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `network_id` | uuid | Required. The network's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `required_confirmation_count` | integer | Required. |
| `change_reason` | string | Required. Why; stored with the policy and its audit event. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. It must record this very request, be from the last five minutes and not yet be used, or the call answers `400` and changes nothing; the change's audit event names that person. |

```sh
curl -sS "$FIATLESS_URL/api/v1/networks/$NETWORK_ID/confirmation-policy" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "required_confirmation_count": 1,
  "change_reason": "$CHANGE_REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The new policy version. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The state refuses the call; `message` says why. The code is `resource_conflict`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `network_id` | uuid |  |
| `policy_id` | uuid |  |
| `version` | integer |  |
| `previous_version` | integer |  |
| `required_confirmation_count` | integer |  |
| `previous_required_confirmation_count` | integer |  |
| `at` | date-time | Database time; transactions seen from then on need the new count. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "policy_id": "7a276a35-1876-5c11-a2d5-f2c778685928",
  "version": 2,
  "previous_version": 1,
  "required_confirmation_count": 8,
  "previous_required_confirmation_count": 6,
  "at": "2026-12-09T07:41:54.612226Z"
}
```

### Set payout fee limits {#setfeepolicy}

`setFeePolicy` · `POST /api/v1/networks/{network_id}/fee-policy` · scope `admin:chains`

Sets the most an EVM network's payouts and sweeps may spend in network
fees, with an audit event, as the next revision of its fee policy. The
api prices with the newest revision from its next start; revisions are
never changed or removed. A transfer priced past either fee ceiling
waits until the fee falls, one whose gas passes the gas ceiling fails,
and the treasury keeps the most one payout may spend aside for each.

A built-in network starts from compiled limits: 200,000 gas, 50 gwei and
0.005 ETH a payout on Ethereum and Sepolia; 200,000 gas, 5 gwei and
0.001 BNB on BSC and its testnet. A network added with Add an EVM
network starts from the limits it was added with.

The three ceilings are required. Each basis-point field left out keeps
the newest revision's value, or the default: the gas estimate +20%
(12000), twice the head block's base fee (20000), and the priority fee
at 10000, 12000 or 15000 as a payout's `fee_policy` is slow, normal or
fast.

Refused with `404` when the id names no EVM network, and with `409`
when the newest revision already sets these limits or another change
was written first.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `network_id` | uuid | Required. The network's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `maximum_gas_limit` | integer | Required. The most gas one payout or sweep transfer may sign. |
| `maximum_fee_per_gas_atomic` | string | Required. A whole number of the network's native wei, above 0 and at most 2^256 - 1, with no sign or leading zero. |
| `maximum_total_fee_atomic` | string | Required. A whole number of the network's native wei, above 0 and at most 2^256 - 1, with no sign or leading zero. |
| `gas_headroom_bps` | integer | Optional. Basis points; 10000 is 1x. |
| `base_fee_headroom_bps` | integer | Optional. Basis points; 10000 is 1x. |
| `slow_fee_multiplier_bps` | integer | Optional. Basis points; 10000 is 1x. |
| `normal_fee_multiplier_bps` | integer | Optional. Basis points; 10000 is 1x. |
| `fast_fee_multiplier_bps` | integer | Optional. Basis points; 10000 is 1x. |
| `change_reason` | string | Required. Why; stored with the revision and its audit event. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. It must record this very request, be from the last five minutes and not yet be used, or the call answers `400` and changes nothing; the change's audit event names that person. |

```sh
curl -sS "$FIATLESS_URL/api/v1/networks/$NETWORK_ID/fee-policy" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "maximum_gas_limit": 1,
  "maximum_fee_per_gas_atomic": "50000000000",
  "maximum_total_fee_atomic": "50000000000",
  "change_reason": "$CHANGE_REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The new revision; the api prices with it from its next start. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The state refuses the call; `message` says why. The code is `resource_conflict`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `network_id` | uuid |  |
| `revision` | integer |  |
| `previous_revision` | integer | 0 when the network had none. |
| `gas_headroom_bps` | integer | Basis points; 10000 is 1x. |
| `base_fee_headroom_bps` | integer | Basis points; 10000 is 1x. |
| `slow_fee_multiplier_bps` | integer | Basis points; 10000 is 1x. |
| `normal_fee_multiplier_bps` | integer | Basis points; 10000 is 1x. |
| `fast_fee_multiplier_bps` | integer | Basis points; 10000 is 1x. |
| `maximum_gas_limit` | integer | The most gas one payout or sweep transfer may sign. |
| `maximum_fee_per_gas_atomic` | string | A whole number of the network's native wei, above 0 and at most 2^256 - 1, with no sign or leading zero. |
| `maximum_total_fee_atomic` | string | A whole number of the network's native wei, above 0 and at most 2^256 - 1, with no sign or leading zero. |
| `status` | string | Always `pending_restart`. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
  "revision": 2,
  "previous_revision": 1,
  "gas_headroom_bps": 12000,
  "base_fee_headroom_bps": 20000,
  "slow_fee_multiplier_bps": 10000,
  "normal_fee_multiplier_bps": 12000,
  "fast_fee_multiplier_bps": 15000,
  "maximum_gas_limit": 300000,
  "maximum_fee_per_gas_atomic": "200000000000",
  "maximum_total_fee_atomic": "30000000000000000",
  "status": "pending_restart"
}
```

### Describe a token {#describetoken}

`describeToken` · `GET /api/v1/networks/{network_id}/assets/describe` · scope `admin:chains`

Reads a token contract through the network's node: its standard,
name, symbol and decimals, the asset `id` it would be listed under,
and its state when it is listed already.

Refused with `409` when no runtime in this process can read the
network's contracts (`no_describer`), the contract is not a token
(`not_a_token`), or its standard cannot be listed
(`unsupported_standard`).

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `network_id` | uuid | Required. The network's `id`. |

<p class="fl-label">Query</p>

| Name | Type | Note |
|---|---|---|
| `contract` | string | Required. The token's contract address, or its mint on Solana. |

```sh
curl -sS "$FIATLESS_URL/api/v1/networks/$NETWORK_ID/assets/describe?contract=$CONTRACT" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The token as the node reports it. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The token cannot be described; `error.code` says why. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | The network's node did not answer, or what the call reads is unavailable; try again later. The code is `service_unavailable`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `network_id` | uuid |  |
| `standard` | string |  |
| `contract` | string | The contract as the network writes it. |
| `name` | string |  |
| `symbol` | string |  |
| `decimals` | integer |  |
| `asset_id` | uuid | The asset `id` the token is or would be listed under. |
| `already_admitted` | boolean |  |
| `state` | string or null | The listed asset's state; null when the token is not listed. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "network_id": "6e0b6d56-aada-4742-9834-e30fa25e13ce",
  "standard": "evm_erc20",
  "contract": "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238",
  "name": "USDC",
  "symbol": "USDC",
  "decimals": 6,
  "asset_id": "2d75d82c-7765-51fa-8c11-98038bbf6187",
  "already_admitted": false,
  "state": null
}
```

### Admit a token {#admittoken}

`admitToken` · `POST /api/v1/networks/{network_id}/assets` · scope `admin:chains`

Lists a token on the network as an inert asset, with an audit event:
the scanner starts decoding it, and nothing is credited or paid in it
until it is enabled. The contract is read again, and `decimals` must
be what the chain reports. `status` is `adopted` once the network's
checkpoint takes the token (its scanner reloads before its next
block), or `admitted`, answered with `200`, when the token was
admitted already.

Refused with `409` for the reasons `describeToken` gives, when
`decimals` differs from the chain's (`decimals_mismatch`), a scanner
tick held the network for the whole wait (`scanner_busy`), the
network's checkpoint is halted (`checkpoint_halted`), or other
admissions on the network won every attempt (`allowlist_raced`).

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `network_id` | uuid | Required. The network's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `contract` | string | Required. |
| `coin` | string | Required. The `code` of the coin the token is. |
| `decimals` | integer | Required. The decimals the person expects; the chain's must match. |
| `reason` | string | Required. Why; stored with the audit event. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. It must record this very request, be from the last five minutes and not yet be used, or the call answers `400` and changes nothing; the change's audit event names that person. |

```sh
curl -sS "$FIATLESS_URL/api/v1/networks/$NETWORK_ID/assets" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "contract": "$CONTRACT",
  "coin": "$COIN",
  "decimals": 0,
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The token was admitted already; nothing changed. |
| `202` | Admitted, inert until it is enabled. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The token was not admitted; `error.code` says why. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | The network's node did not answer, or what the call reads is unavailable; try again later. The code is `service_unavailable`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `asset_id` | uuid |  |
| `revision` | integer | The network's token list revision that holds the token. |
| `asset_count` | integer | How many assets that revision lists. |
| `already_admitted` | boolean |  |
| `status` | enum | One of `adopted`, `admitted`. |
| `message` | string | What happened and what to do next, for people. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "asset_id": "2d75d82c-7765-51fa-8c11-98038bbf6187",
  "revision": 3,
  "asset_count": 3,
  "already_admitted": true,
  "status": "admitted",
  "message": "USDC was already admitted on Ethereum Sepolia; nothing changed. If it is still pending, enable it on the network's page."
}
```

### Enable a token {#enabletoken}

`enableToken` · `POST /api/v1/networks/{network_id}/assets/{asset_id}/enable` · scope `admin:chains`

Turns on deposits, payouts or both for an admitted token, with an
audit event naming where a person checked the contract
(`verification_source`). The scanner's current block is recorded as the point
the check was made at.

Refused with `409` when the token is enabled already
(`already_active`), is not waiting to be enabled
(`asset_not_pending`), the network has no usable checkpoint yet
(`checkpoint_unusable`), or another asset of the token's coin is
active on the network and `confirm_same_coin` is not `true`
(`coin_already_active`).

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `network_id` | uuid | Required. The network's `id`. |
| `asset_id` | uuid | Required. The asset's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `deposit` | boolean | Optional. Turn on deposits. At least one of `deposit` and `withdraw` must be `true`. |
| `withdraw` | boolean | Optional. Turn on payouts. |
| `verification_source` | string | Required. Where a person checked the contract, such as the issuer's page. |
| `reason` | string | Required. Why; stored with the audit event. |
| `confirm_same_coin` | boolean | Optional. `true` turns the token on beside another active asset of its coin on the network; without it that answers `409` (`coin_already_active`). |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. It must record this very request, be from the last five minutes and not yet be used, or the call answers `400` and changes nothing; the change's audit event names that person. |

```sh
curl -sS "$FIATLESS_URL/api/v1/networks/$NETWORK_ID/assets/$ASSET_ID/enable" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "verification_source": "$VERIFICATION_SOURCE",
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The token is enabled. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The token was not enabled; `error.code` says why. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `asset_id` | uuid |  |
| `verified_position` | integer | The block the check was recorded at. |
| `verified_block_hash` | string |  |
| `audit_event_id` | uuid |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "asset_id": "2d75d82c-7765-51fa-8c11-98038bbf6187",
  "verified_position": 100,
  "verified_block_hash": "0x6e54eeb090063163004d0a845f61a522fe0892bdd1bc80bbcdf46f1bdef300e4",
  "audit_event_id": "efe806f4-e884-5cb3-9449-7f6ba196cb35"
}
```

## Coins

The coins each network's assets settle as.

### Create a coin {#createcoin}

`createCoin` · `POST /api/v1/coins` · scope `admin:chains`

Creates a coin, with an audit event, exactly as a seed would: its `id`
comes from its `code`. Each `rate_sources` entry maps a rate provider
to that provider's instrument for the coin.

A price source decides what a payout counts against the limits, so a
person creates a coin: `console_audit_event_id` names the console's
audit event, which must record this body as sent, be from the last
five minutes and not yet be used, or the call answers `400`.

Refused with `409` when a coin with that `code` exists, or when another
coin already has one of the instruments, as
`POST /coins/{id}/rate-sources` refuses it.

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `code` | string | Required. Lower-cased and trimmed before it is checked. |
| `name` | string | Required. Trimmed. Control, format, line separator and replacement (U+FFFD) characters are refused. |
| `symbol` | string | Required. Trimmed. Control, format, line separator and replacement (U+FFFD) characters are refused. |
| `logo_url` | string | Optional. Empty, or `/static/<name>.svg` or `.png`. |
| `rate_sources` | object | Optional. Each rate provider's instrument for the coin, by provider, such as `XXBTZUSD` for `kraken`. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/coins" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "code": "$CODE",
  "name": "$NAME",
  "symbol": "$SYMBOL",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `201` | The new coin. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `409` | The state refuses the call; `message` says why. The code is `resource_conflict`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">201 Created</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `code` | string |  |
| `name` | string |  |
| `symbol` | string |  |
| `logo_url` | string or null | A path on the install's own origin, such as `/static/btc.svg`; null when the coin has no logo. |

<p class="fl-caption">Example · 201 Created</p>

```json
{
  "id": "a2195159-ef67-5d95-863e-acc9ce95f147",
  "code": "eurc",
  "name": "EURC",
  "symbol": "EURC",
  "logo_url": null
}
```

### Set price sources {#setcoinratesources}

`setCoinRateSources` · `POST /api/v1/coins/{id}/rate-sources` · scope `admin:chains`

Replaces the coin's whole price-source mapping, with an audit event
naming the mapping before and after: each entry maps a rate provider
to that provider's instrument for the coin. A provider left out or
sent empty has no source. Nothing else on the coin changes. The
collector asks the new instruments at its next poll, with no restart.
Under `auto` the coin's payouts wait for approval for 24 hours after.

The audit event names the person the console's audit event names
(`console_audit_event_id`), which must record this coin and exactly
this `rate_sources` and `reason`, be from the last five minutes and not
yet be used, or the call answers `400` and changes nothing.

Refused with `400` for a provider the install does not collect from or
an instrument in another venue's spelling, and with `409` when another
coin already has the instrument, which would leave both unpriced by
that provider.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `rate_sources` | object | Required. The coin's whole mapping, by provider: `kraken`, `bitfinex`, `bitstamp`, `gemini` or `btse`. An empty instrument removes that provider. |
| `reason` | string | Required. Why the sources change, kept in the audit event. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/coins/$COIN_ID/rate-sources" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "rate_sources": {
    "kraken": "XXBTZUSD",
    "bitstamp": "btcusd",
    "gemini": ""
  },
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The coin's price sources as they are now. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `409` | The state refuses the call; `message` says why. The code is `resource_conflict`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `id` | uuid |  |
| `code` | string |  |
| `rate_sources` | object | The instrument each provider is asked for, by provider. |
| `audit_event_id` | uuid |  |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "id": "a2195159-ef67-5d95-863e-acc9ce95f147",
  "code": "eurc",
  "rate_sources": {
    "bitstamp": "eurcusd",
    "kraken": "EURCUSD"
  },
  "audit_event_id": "f27b09dd-9884-5d83-8cb4-5aa3d54f223a"
}
```

## Transactions

One Bitcoin transaction's inputs and outputs, read from the network's node.

### Get a Bitcoin flow {#getbitcoinflow}

`getBitcoinFlow` · `GET /api/v1/transactions/{id}/bitcoin-flow` · scope `admin:chains`

A Bitcoin transaction's inputs and outputs, read from the network's
node at the block the install recorded it in. The request picks no
node, block or hash; they come from the stored transaction. When they
cannot be read, `status` is `unavailable` and `reason` says why in
words, still with `200`.

<p class="fl-label">Path</p>

| Name | Type | Note |
|---|---|---|
| `id` | uuid | Required. The resource's `id`. |

```sh
curl -sS "$FIATLESS_URL/api/v1/transactions/$TRANSACTION_ID/bitcoin-flow" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The transaction's inputs and outputs, or why there are none. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | The network's node did not answer, or what the call reads is unavailable; try again later. The code is `service_unavailable`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `supported` | boolean | Whether the transaction is on a Bitcoin network. |
| `status` | enum | One of `available`, `unavailable`. |
| `reason` | string | Optional. Why the inputs and outputs are unavailable, in words. |
| `tx_hash` | string |  |
| `network_id` | uuid |  |
| `source` | string | Always `bitcoin-core`. |
| `observed_at` | date-time |  |
| `inputs` | object[] |  |
| `inputs[].index` | integer |  |
| `inputs[].txid` | string | Optional. The transaction whose output this input spends; absent for a coinbase. |
| `inputs[].vout` | integer | Optional. |
| `inputs[].address` | string | Optional. |
| `inputs[].value_sats` | string or null | The spent output's value in satoshis; null when the node did not give it. |
| `inputs[].coinbase` | boolean | Optional. |
| `inputs[].script_type` | string | Optional. |
| `inputs[].script_hex` | string | Optional. |
| `outputs` | object[] |  |
| `outputs[].index` | integer |  |
| `outputs[].address` | string | Optional. |
| `outputs[].value_sats` | string | In satoshis. |
| `outputs[].script_type` | string | Optional. |
| `outputs[].script_hex` | string | Optional. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "supported": true,
  "status": "available",
  "tx_hash": "d932b0bcbe737d901dc9d7404d49ab14ac8c7162f58a3ab8726736438153dc09",
  "network_id": "3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3",
  "source": "bitcoin-core",
  "observed_at": "2026-12-09T07:41:52.113099779Z",
  "inputs": [
    {
      "index": 0,
      "txid": "6f2b3c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f809",
      "vout": 1,
      "address": "tb1pqqqqp399et2xygdj5xreqhjjvcmzhxw4aywxecjdzew6hylgvsesf3hn0c",
      "value_sats": "25162000",
      "script_type": "witness_v1_taproot",
      "script_hex": "5120000000c4a5cad46221b2a187905e5266362b99d5e91c6ce24d165dab93e86433"
    }
  ],
  "outputs": [
    {
      "index": 0,
      "address": "tb1p4qhjn9zdvkux4e44uhx8tc55attvtyu358kutcqkudyccelu0wasjpkd5c",
      "value_sats": "25000000",
      "script_type": "witness_v1_taproot",
      "script_hex": "5120a82f29944d65b86ae6b5e5cc75e294ead6c59391a1edc5e016e3498c67fc7bbb"
    },
    {
      "index": 1,
      "address": "tb1pqqqqp399et2xygdj5xreqhjjvcmzhxw4aywxecjdzew6hylgvsesf3hn0c",
      "value_sats": "160590",
      "script_type": "witness_v1_taproot",
      "script_hex": "5120000000c4a5cad46221b2a187905e5266362b99d5e91c6ce24d165dab93e86433"
    }
  ]
}
```

## Catalog

The sources behind USD rates.

### List rate sources {#listratesources}

`listRateSources` · `GET /api/v1/admin/rates/sources` · scope `admin:chains`

What is behind every USD rate `listRates` answers: each provider's
polling, each mapped (coin, provider) pair's state, whatever it is, and
each pair's latest valid observation, stale and outlying ones included,
with whether it backs its coin's price now. This call never asks a
provider. Rates still go stale while `collection_enabled` is `false`.

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/rates/sources" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The providers, the pairs and their observations. Headers: `Cache-Control`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | Stored rates could not be read. The code is `rates_unavailable`. A coin with no fresh rate is not this error: it comes back in a `200`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `collection_enabled` | boolean | Whether this install collects rates; stored rates stay readable when it does not. |
| `providers` | object[] |  |
| `providers[].provider` | enum | One of `kraken`, `bitfinex`, `bitstamp`, `gemini`, `btse`. |
| `providers[].last_attempt_at` | date-time or null |  |
| `providers[].last_success_at` | date-time or null | Successful collection time, not proof that every coin has a fresh price. |
| `providers[].next_poll_at` | date-time or null |  |
| `providers[].last_error_code` | string or null | Safe provider failure classification; null when no error is recorded. |
| `providers[].consecutive_failures` | integer |  |
| `sources` | object[] | One entry per mapped (coin, provider) pair, whatever its state: an operator clearing a suspension finds it without first guessing its coin. |
| `sources[].code` | string | A coin code as stored. A request may send it in any case. At most 128 UTF-8 bytes, with no whitespace, control characters or commas. |
| `sources[].provider` | enum | One of `kraken`, `bitfinex`, `bitstamp`, `gemini`, `btse`. |
| `sources[].enabled` | boolean | False means this pair contributes to no status, quorum, price or peer median. Its observations are still collected and still listed. |
| `sources[].reason` | string or null | `outlier` when the collector suspended it, `recovered` when the collector returned it after its price stayed within half the allowed deviation of its peers for 30 minutes; free operator text when a person decided. Null for a pair whose state has never been changed. |
| `sources[].observed_price` | string or null | The price this source reported when it was suspended. Null unless a collector suspension stands. |
| `sources[].peer_median` | string or null | The median its peers agreed on at that moment. Null unless a collector suspension stands. |
| `sources[].peer_count` | integer or null | How many fresh sources, this one included, that median was taken over. Null unless a collector suspension stands. |
| `sources[].deviation_bps` | integer or null | Distance from that median in basis points. Null unless a collector suspension stands. |
| `sources[].at` | date-time or null | Database time of the last state change; null for a pair never changed. |
| `sources[].by` | string or null | `collector` for an automatic suspension or return, `operator:<api-key-id>` for a person's decision. Null for a pair never changed. |
| `observations` | object[] | Each quoted coin's latest valid stored observation per provider. |
| `observations[].code` | string | A coin code as stored. A request may send it in any case. At most 128 UTF-8 bytes, with no whitespace, control characters or commas. |
| `observations[].provider` | enum | One of `kraken`, `bitfinex`, `bitstamp`, `gemini`, `btse`. |
| `observations[].instrument` | string | Explicit provider-specific market or coin identifier. |
| `observations[].price_usd` | string | Positive USD value per coin, preserved as an exact decimal string. |
| `observations[].source_updated_at` | date-time or null | When the market traded, as the provider says; every provider here supplies its latest trade's time. Null only for a source that supplies none, which may back a degraded price but no fresh one; receipt time is never substituted. |
| `observations[].received_at` | date-time | When Fiatless received this provider observation. |
| `observations[].contributes` | boolean | It backs its coin's price now: recent, its pair enabled, and not rejected as an outlier. False for a stale, suspended or outlying observation, which the price leaves out. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "collection_enabled": true,
  "providers": [
    {
      "provider": "bitstamp",
      "last_attempt_at": "2026-12-09T07:41:51.432012Z",
      "last_success_at": "2026-12-09T07:41:51.432012Z",
      "next_poll_at": "2026-12-10T07:41:51.432012Z",
      "last_error_code": null,
      "consecutive_failures": 0
    },
    {
      "provider": "kraken",
      "last_attempt_at": "2026-12-09T07:41:51.432012Z",
      "last_success_at": "2026-12-09T07:41:51.432012Z",
      "next_poll_at": "2026-12-10T07:41:51.432012Z",
      "last_error_code": null,
      "consecutive_failures": 0
    }
  ],
  "sources": [
    {
      "code": "btc",
      "provider": "bitfinex",
      "enabled": true,
      "reason": null,
      "observed_price": null,
      "peer_median": null,
      "peer_count": null,
      "deviation_bps": null,
      "at": null,
      "by": null
    },
    {
      "code": "btc",
      "provider": "bitstamp",
      "enabled": true,
      "reason": null,
      "observed_price": null,
      "peer_median": null,
      "peer_count": null,
      "deviation_bps": null,
      "at": null,
      "by": null
    },
    {
      "code": "btc",
      "provider": "btse",
      "enabled": true,
      "reason": null,
      "observed_price": null,
      "peer_median": null,
      "peer_count": null,
      "deviation_bps": null,
      "at": null,
      "by": null
    },
    {
      "code": "btc",
      "provider": "gemini",
      "enabled": true,
      "reason": null,
      "observed_price": null,
      "peer_median": null,
      "peer_count": null,
      "deviation_bps": null,
      "at": null,
      "by": null
    },
    {
      "code": "btc",
      "provider": "kraken",
      "enabled": true,
      "reason": null,
      "observed_price": null,
      "peer_median": null,
      "peer_count": null,
      "deviation_bps": null,
      "at": null,
      "by": null
    }
  ],
  "observations": [
    {
      "code": "btc",
      "provider": "bitstamp",
      "instrument": "btcusd",
      "price_usd": "97018",
      "source_updated_at": "2026-12-09T07:41:31.432012Z",
      "received_at": "2026-12-09T07:41:39.432012Z",
      "contributes": true
    },
    {
      "code": "btc",
      "provider": "kraken",
      "instrument": "XXBTZUSD",
      "price_usd": "97012.4",
      "source_updated_at": "2026-12-09T07:41:31.432012Z",
      "received_at": "2026-12-09T07:41:39.432012Z",
      "contributes": true
    }
  ]
}
```

### Set rate source state {#setratesourcestate}

`setRateSourceState` · `POST /api/v1/admin/rates/sources` · scope `admin:chains`

Sets the enabled state of one mapped (coin, provider) pair. A suspended
source is still collected and still appears in a rate's observations,
but contributes to no status, quorum, price or peer median.

The collector suspends a source on its own when its price deviates from
the median of at least three fresh, timestamped peers, and records the
observed price, that median, how many sources it was taken over and the
deviation as evidence. It returns that source by itself once its price
has stayed within half the allowed deviation of its peers for 30
minutes, with an audit event (`rate_source.recover`). A suspension a
person made stays until a person lifts it. Restoring clears the
evidence, and a manual suspension records the operator's `reason`
instead of numbers nobody observed.

`reason` is required in both directions and is stored as written. The
pair's `by` names the calling API key, never `collector`; the audit
event names the person the console's audit event names, which must
record this very switch, be from the last five minutes and not yet be
used, or the call answers `400` and changes nothing.

An unknown `code` (compared without regard to case), or a `provider`
that is not one of the five, answers `400` with `error.field`; a
`provider` with no mapping for that coin answers `404`.

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `code` | string | Required. A coin code as stored. A request may send it in any case. At most 128 UTF-8 bytes, with no whitespace, control characters or commas. |
| `provider` | enum | Required. One of `kraken`, `bitfinex`, `bitstamp`, `gemini`, `btse`. |
| `enabled` | boolean | Required. |
| `reason` | string | Required. Why the state is being changed. Required in both directions; stored as written. |
| `console_audit_event_id` | uuid | Required. The audit event the console recorded for the person, before the call. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/rates/sources" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "code": "btc",
  "provider": "kraken",
  "enabled": false,
  "reason": "$REASON",
  "console_audit_event_id": "$CONSOLE_AUDIT_EVENT_ID"
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The pair's new state, with any collector evidence cleared. Headers: `Cache-Control`. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `404` | The resource does not exist. The code is `resource_not_found`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |
| `503` | Stored rates could not be read. The code is `rates_unavailable`. A coin with no fresh rate is not this error: it comes back in a `200`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `code` | string | A coin code as stored. A request may send it in any case. At most 128 UTF-8 bytes, with no whitespace, control characters or commas. |
| `provider` | enum | One of `kraken`, `bitfinex`, `bitstamp`, `gemini`, `btse`. |
| `enabled` | boolean | False means this pair contributes to no status, quorum, price or peer median. Its observations are still collected and still listed. |
| `reason` | string or null | `outlier` when the collector suspended it, `recovered` when the collector returned it after its price stayed within half the allowed deviation of its peers for 30 minutes; free operator text when a person decided. Null for a pair whose state has never been changed. |
| `observed_price` | string or null | The price this source reported when it was suspended. Null unless a collector suspension stands. |
| `peer_median` | string or null | The median its peers agreed on at that moment. Null unless a collector suspension stands. |
| `peer_count` | integer or null | How many fresh sources, this one included, that median was taken over. Null unless a collector suspension stands. |
| `deviation_bps` | integer or null | Distance from that median in basis points. Null unless a collector suspension stands. |
| `at` | date-time or null | Database time of the last state change; null for a pair never changed. |
| `by` | string or null | `collector` for an automatic suspension or return, `operator:<api-key-id>` for a person's decision. Null for a pair never changed. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "code": "btc",
  "provider": "bitstamp",
  "enabled": false,
  "reason": "Stale prices during maintenance",
  "observed_price": null,
  "peer_median": null,
  "peer_count": null,
  "deviation_bps": null,
  "at": "2026-12-09T07:41:54.218528Z",
  "by": "operator:console"
}
```

## Operations

Monitoring for the operator.

### Get metrics {#getmetrics}

`getMetrics` · `GET /api/v1/admin/metrics` · scope `admin:metrics`

Text exposition (`text/plain; version=0.0.4`) of the install's
backlogs and parked state machines: wallet and withdrawal counts by
status, webhook delivery counts, unresolved reconciliation and reorg
cases, unpublished outbox depth and age, per-network scanner
checkpoint freshness and lag behind the node's head, and how long
money has waited: deposits no sweep has handled, payouts in no block,
and lanes that owe work and finish none.

The series describe the whole install, except `fiatless_ready`, the
answering replica's readiness. The route needs a key because those
counts reveal business volume; scrape it with a key holding only
`admin:metrics`.

Responses are cached briefly, so a fast scrape interval does not turn
into database load. A scrape that cannot read state returns `503` with
no series rather than a successful all-zero body.

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/metrics" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | Prometheus text exposition. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `503` | Operational state could not be read; no series are emitted. |

## Webhooks

Which private addresses merchants' webhook endpoints may reach.

### Read the private-address setting {#getwebhookprivateaddresses}

`getWebhookPrivateAddresses` · `GET /api/v1/admin/webhooks/private-addresses` · scope `admin:chains`

Which private addresses webhook endpoints may reach. With
`block_private_addresses` on, the default, an endpoint must reach a
public address; off, it may also reach exactly the `allowlist`'s
addresses and ranges. Until an operator first sets it, the `allowlist`
holds the seven private ranges turning the block off offers.

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/webhooks/private-addresses" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}'
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The setting. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `block_private_addresses` | boolean | On, an endpoint must reach a public address that is no cloud metadata service. |
| `allowlist` | string[] | What an endpoint may also reach while the block is off, each as a CIDR range: one address reads `/32` or `/128`. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "block_private_addresses": true,
  "allowlist": [
    "10.0.0.0/8",
    "172.16.0.0/12",
    "192.168.0.0/16",
    "127.0.0.0/8",
    "::1/128",
    "fc00::/7",
    "100.64.0.0/10"
  ]
}
```

### Set the private-address setting {#setwebhookprivateaddresses}

`setWebhookPrivateAddresses` · `POST /api/v1/admin/webhooks/private-addresses` · scope `admin:chains`

Replaces the setting, with an audit event. Registering an endpoint
named by an address literal checks it at once; every delivery checks
the address it connects to, whatever a DNS answer said before, from
the delivery worker's next pass on. So an endpoint registered while its
range was allowed is refused once the block is back on.

The allowlist is the only authority, with one rule beside it. A cloud
metadata or credential service answers for the host itself, so
169.254.169.254, fd00:ec2::254, AWS's 169.254.170.2, 169.254.170.23
and fd00:ec2::23, Alibaba Cloud's 100.100.100.200 and Azure's
168.63.129.16 are refused while the block is on, and with it off pass
only when the allowlist names the address by itself, never through a
range around it such as the starting fc00::/7 and 100.64.0.0/10. With
the block off, any key holding `webhooks:manage` can make the install
POST to a listed address and read from each delivery's status code what
answered there. List only the hosts your receivers run on.

<p class="fl-label">Body</p>

| Field | Type | Note |
|---|---|---|
| `block_private_addresses` | boolean | Required. |
| `allowlist` | string[] | Required. Addresses such as `10.0.0.5` and CIDR ranges such as `10.0.0.0/8`, with no bits set past the mask; `[]` for none. Kept while the block is on. |

```sh
curl -sS "$FIATLESS_URL/api/v1/admin/webhooks/private-addresses" \
  --variable %FIATLESS_KEY --expand-header 'Authorization: Bearer {{FIATLESS_KEY}}' \
  --json @- <<JSON
{
  "block_private_addresses": false,
  "allowlist": [
    "$ALLOWLIST"
  ]
}
JSON
```

<p class="fl-label">Responses</p>

| Status | Meaning |
|---|---|
| `200` | The setting now. |
| `400` | A malformed value or query string, an unknown field or query parameter, a body member sent twice or matching a field only in another case, a bad cursor, or an `Idempotency-Key` header sent empty or twice. The codes are `invalid_request` and `idempotency_key_required`. |
| `401` | No API key, or one the install does not know. The code is `authentication_required`. Headers: `WWW-Authenticate`. |
| `403` | The key lacks the scope this call needs. The code is `permission_denied`. |
| `415` | The body was not sent as `application/json`. The code is `unsupported_media_type`. |
| `500` | The install failed; the details stay in its logs. The code is `internal_error`. |

<p class="fl-label">200 OK</p>

| Field | Type | Note |
|---|---|---|
| `block_private_addresses` | boolean | On, an endpoint must reach a public address that is no cloud metadata service. |
| `allowlist` | string[] | What an endpoint may also reach while the block is off, each as a CIDR range: one address reads `/32` or `/128`. |

<p class="fl-caption">Example · 200 OK</p>

```json
{
  "block_private_addresses": false,
  "allowlist": [
    "10.20.0.0/16"
  ]
}
```
