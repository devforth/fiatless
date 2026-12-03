---
title: "Rates"
---

# Rates

Where USD prices come from, and what a stale price changes. Under the shipped
[payout approval](../run/money-lanes.md#payout-approval), a payout of a coin with no fresh price waits for a person.

## A coin's price sources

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

The change is recorded in the audit log with your name, the reason, and the mappings before and after. It needs the
`custom:coins.price_sources` permission, which the seeded operator role holds. Through the API it is
`POST /api/v1/coins/{id}/rate-sources` under the `admin:chains` scope.
