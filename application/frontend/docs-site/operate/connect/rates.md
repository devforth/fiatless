---
title: "Rates"
---

# Rates

Where USD prices come from, and what a stale price changes. Under the shipped
[payout approval](../run/money-lanes.md#payout-approval), USDT and USDC count as 1 USD; a payout of another coin with no
fresh price waits for a person.

A price is a market reference, never a quote: it values balances in the console, sizes the approval limits, and is
kept beside each confirmed payment as its USD value then. It changes no balance, deposit or payout.

Each coin's last fresh price of a UTC day is kept as that day's close (`market_rate_daily`). The console's charts value
a past day at its close, never at today's price; a payment or payout counts at its own rate, and one without a rate is
counted apart as without a price ([Rare cases](#late-usd-rate)).

## Turn it on {#turn-it-on}

Collection is off until you set `RATES_ENABLED=true`; with it off no price is fresh, so under the shipped approval mode
every payout but those of USDT and USDC waits for a person, and Home says so.

| Setting | Default | Meaning |
|---|---|---|
| `RATES_ENABLED` | false | Starts the collector. |
| `RATES_MAX_AGE` | 5m | How old a trade may be and still count, from about 2 minutes (three rounds of the slowest provider) to 5 minutes. |
| `RATES_MAX_DEVIATION_BPS` | 200 | How far sources may disagree and still make a price, from 1 to 1000 basis points; 200 is 2%. |

Turning it off keeps what was collected; those prices go stale on their own. A provider outage never holds deposits or
sweeps; under the shipped approval mode, a payout of a coin it leaves without a fresh price waits for a person, unless
it is USDT or USDC.

## The five providers {#providers}

Each provider is asked on its own, about every 25 seconds, for the newest direct-USD trade of each coin it prices, with
the trade's own time. None needs a key, so none has a setting. What leaves your host is the market symbols asked:
nothing about your install, its addresses or its amounts.

| Provider | Its published free limit | What the collector asks |
|---|---|---|
| Kraken | One public call a second or less stays within its limit | Up to 8 coins a round, at most one call a second |
| Bitfinex | 15 trade calls a minute | Up to 7 coins a round, one call every 5 seconds |
| Bitstamp | 400 calls a second, 10,000 per 10 minutes | Up to 8 coins a round, at most one call a second; the last hour of trades only, so a quiet market is no price rather than an old one |
| Gemini | 120 calls a minute, at most one a second advised | Up to 8 coins a round, at most one call a second |
| BTSE | 15 query calls a second | Up to 8 coins a round, two calls a second; it trades TRX against USD every few seconds, where the others go quiet for an hour |

Limits as their documentation gave them on 2026-09-06 (BTSE on 2026-11-26); they can change. A provider with no
market for a coin is not asked about it.

**Free access is not a licence.** A public endpoint that needs no key grants no right to redistribute or commercially
use its data. Each exchange's terms govern its own market data, and Fiatless claims no commercial licence for any of
them. Read the terms that apply to your business before you turn collection on, and before you show prices to your
customers.

## Fresh, degraded, disputed, stale {#states}

A price is judged when it is read, on the database clock, so a stopped collector cannot leave a price fresh.

| State | Meaning | Used for approval limits |
|---|---|---|
| Fresh | At least two sources traded within `RATES_MAX_AGE` and agree within `RATES_MAX_DEVIATION_BPS` | Yes |
| Degraded | One recent source only | No; the console still counts it in totals and says it is priced from one source |
| Disputed | Recent sources that do not agree | No |
| Stale | Nothing recent enough; the console shows the last price and its age | No |
| Unavailable | No price ever, or no provider prices the coin | No |

Two agreeing prices give their midpoint, three or more their median. With three or more fresh sources, a price
further than the allowed deviation from the median is left out before agreement is judged, so one bad source does not
make the whole coin disputed.

## A source that prices a coin wrongly {#suspended-sources}

When a poll stores a price further than `RATES_MAX_DEVIATION_BPS` from the median of at least three fresh peers, the
collector suspends that source for that coin and keeps the evidence: the price, the peers' median, how many there
were and the distance. A suspended source is still asked and its prices still shown, but it counts toward nothing.
Two disagreeing sources suspend nothing: with no third there is no telling which is wrong, and the coin is disputed.

A source the collector suspended comes back by itself once its price has stayed within half the allowed deviation of its
peers for 30 minutes, recorded in the audit log as `rate_source.recover`. One a person suspended stays until a person
lifts it. On the console's **Prices** page each source of each coin is **Counting**, **Silent** (a market is mapped but
nothing recent came from it, often the first sign a provider broke), **Excluded** (suspended) or **No market**. With the
`custom:rate_sources.configure` permission you can exclude a source, giving a reason, or let an excluded one count
again. Either switch asks for a code from your authenticator app. The API route, `POST /api/v1/admin/rates/sources`
(`admin:chains`), takes a switch only with the console's audit row of it, so a key alone cannot make one.

## A coin's price sources {#price-sources}

Each coin names, for every rate provider that prices it, the market that provider is asked: Kraken, Bitfinex,
Bitstamp, Gemini and BTSE. A provider with no market for a coin is not asked about it.

To change them, open the coin's page: on a network's page, select the asset's symbol in its Assets table. Under
Price sources, select **Edit price sources**, change the markets, give a reason and save.

- Each market must be written the way its provider spells it: an uppercase Kraken pair ending in USD such as
  `XXBTZUSD`, a Bitfinex symbol such as `tBTCUSD`, a lowercase Bitstamp or Gemini pair such as `btcusd`, an uppercase
  BTSE pair such as `BTC-USD`. Anything else is refused and nothing changes.
- An empty field stops that provider pricing the coin.
- One market prices one coin: a market another coin already uses is refused.
- The next price poll asks the new markets; no restart is needed.
- Only the price sources change. The coin's code, name, symbol and its networks stay as they are.

Map only a direct USD market: the collector never takes a USDT pair for USD, and never assumes a stablecoin is worth one
dollar. Only the payout limits count [USDT and USDC](../run/money-lanes.md#one-usd-tokens) as 1 USD.

The change is recorded in the audit log with your name, the reason, and the mappings before and after. Saving asks for a
code from your authenticator app. Under the shipped approval mode the coin's payouts then wait for approval for 24
hours, unless it is USDT or USDC, and SecurityControlChanged pages. It needs the `custom:coins.price_sources`
permission, which only security_admin holds until a role is granted it; so does creating a coin with price sources. The
API route, `POST /api/v1/coins/{id}/rate-sources` (`admin:chains`), takes a change only with the console's audit row of
it, so a key alone cannot change a price source.

## On a test network {#testnet}

The prices are mainnet market prices, whatever the network: a test coin has no USD value. The console labels them so,
and a coin with no price sources, such as a test token, always waits for approval under the shipped mode, unless it is a
[test USDT or USDC the limits count as 1 USD](../run/money-lanes.md#one-usd-tokens).

## Rare cases {#rare-cases}

### A transaction confirmed without a fresh price {#late-usd-rate}

It keeps no USD rate at its confirmation. The first fresh price within 24 hours after it is kept instead, with the time
it was taken (`transaction_usd_rates.rated_at`). If none comes by then, its USD value stays unknown: the console's lists
show "—" for it and the charts count it as without a price.

### Days before the first close {#before-first-close}

A treasury chart in USD starts after the last day it held a coin with no close yet, and leaves out a coin that never
had one, as the total leaves out a coin with no price. With no close at all it says "No daily price yet". A chart in
one asset's own units needs no price and shows every day.
