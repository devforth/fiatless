---
title: "Rates"
---

# Rates

Fiatless can collect USD prices. They value balances in the console and size the payout limits. They change no balance,
deposit or payout.

For the payout limits only, USDT and USDC count as 1 USD and need no price. Under the shipped
[payout approval](../run/money-lanes.md#payout-approval), a payout of any other coin without a fresh price waits for a
person. Deposits and sweeps never wait for a price.

## Turn it on {#turn-it-on}

Set `RATES_ENABLED=true` on the api and create its container again. It is off by default.

Five exchanges are asked, about every 25 seconds: Kraken, Bitfinex, Bitstamp, Gemini and BTSE. None needs a key. Only
market symbols leave your host.

A free public endpoint is not a licence to use its data commercially. Read each exchange's terms before you turn this
on, and before you show prices to your customers.

## Fresh, degraded, disputed, stale {#states}

| State | Meaning | Counts for the payout limits |
|---|---|---|
| Fresh | At least two sources traded within 5 minutes and agree within 2% | Yes |
| Degraded | One recent source only | No |
| Disputed | Recent sources that do not agree | No |
| Stale | Nothing recent; the console shows the last price and its age | No |
| Unavailable | No price ever, or no provider prices the coin | No |

## A source that prices a coin wrongly {#suspended-sources}

A source more than 2% from the median of at least three others is suspended for that coin. It counts again by itself
after 30 minutes close to the others.

You can also exclude a source, or let it count again, on the console's **Prices** page. It needs the
`custom:rate_sources.configure` permission, a reason and a code from your authenticator app. A source a person excluded
stays out until a person lets it back.

## A coin's price sources {#price-sources}

Each coin names the market each provider is asked for. To change them, open the coin's page from a network's Assets
table, select **Edit price sources**, give a reason and save.

- Write each market as its provider spells it: `XXBTZUSD` on Kraken, `tBTCUSD` on Bitfinex, `btcusd` on Bitstamp and
  Gemini, `BTC-USD` on BTSE.
- Map direct USD markets only, never a USDT pair.
- An empty field stops that provider pricing the coin.
- One market prices one coin.

The change counts at the next poll. It needs the `custom:coins.price_sources` permission and a code. Under the shipped
approval mode the coin's payouts then wait for approval for 24 hours, unless it is USDT or USDC.

On a test network the prices are mainnet prices. A test coin with no price sources waits for approval, unless it counts as
USDT or USDC.

## Rare cases {#rare-cases}

**A payment confirmed without a fresh price** takes the first fresh price of the next 24 hours. If none comes, its USD
value stays unknown and the console shows "—".
