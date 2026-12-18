---
title: "Tokens"
external: [function_selector]
---

# Tokens

List a token, check it, and turn on its deposits and payouts. Each network's own coin (TRX, ETH, BNB, BTC, SOL, XRP)
comes with the network; every other asset is listed by a person.

Listing is two audited steps, the same on every deployment, from the console or the operator API:

```
add     ->  the scanner can read the token. Nothing may move it yet.
enable  ->  the token becomes usable, deposits, payouts or both.
```

Each records an `audit_events` row naming you and your reason. Once enabled, a token is accepted and paid out at
once, mainnet included: check its contract on the issuer's own page before you enable it.

## Before you start {#before-you-start}

You need:

- the **network** it lives on;
- the token's **contract address**: the base58check address on Tron, the 0x address on EVM, the mint on Solana;
- the **ledger coin** it settles as, by code (Assets lists them; **New asset** in its More menu adds one, audited, on
  every deployment);
- a scanner that is running for that network. Enabling records the block it was verified at, and a halted or unscanned
  network has no honest answer to give.

**Verify the contract independently first.** The address is the asset's identity forever: what names a listed asset
is immutable, and a list of assets is never edited, only followed by a new one. A wrong address means a new list and a
permanent record of the mistake.

**List only a standard implementation of its standard.** Fiatless records a token's movements from its transfers and
checks each address's balance against them. A token whose transfers move another amount than they name, or whose
balances change without a transfer (fee-on-transfer, rebasing and interest-bearing tokens), reads as a gap between the
ledger and the chain at every address that holds it, and is not supported.

The console reads the token's decimals, symbol and name from the contract itself and refuses any other number, so a
decimals figure a listing site got wrong never becomes permanent. Wrong decimals would scale every amount of the token.
The common tokens, as their contracts answered `name()`, `symbol()` and `decimals()` on 2026-10-13:

| Network | Token | Contract | Decimals |
|---|---|---|---|
| Tron | Tether USD (USDT) | `TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t` | 6 |
| Ethereum | Tether USD (USDT) | `0xdAC17F958D2ee523a2206206994597C13D831ec7` | 6 |
| Ethereum | USD Coin (USDC) | `0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48` | 6 |
| BSC | Tether USD (USDT) | `0x55d398326f99059fF775485246999027B3197955` | 18 |
| BSC | USD Coin (USDC) | `0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d` | 18 |

To check a row yourself, ask the token: `eth_call` of `0x313ce567` on the contract (EVM), or TronGrid's
`wallet/triggerconstantcontract` with `function_selector` `decimals()` (Tron).

### Issuer controls {#issuer-controls}

Tether can blacklist an address or pause its USDT on Tron and Ethereum, and Circle its Ethereum USDC. A payout the
token refuses is named `token_refuses_the_transfer` or `token_refuses_the_treasury`, and a sweep from a deposit
address it refuses `token_refuses_the_transfer`. While it refuses the treasury's own transfer, as under a pause or a
blacklisted treasury, its sweeps wait, uncharged, and resume by themselves once it accepts that transfer again
([DepositsNotSwept](../alerts/sweeps.md#depositsnotswept)). The two BSC tokens have neither control today.

BSC USDC is an upgradeable proxy (EIP-1967), so a blacklist or a pause can arrive with an upgrade. `eth_getStorageAt`
of slot `0x360894a13ba1a3210667c828492db98dca3e2076cc3735a920a3ca505d382bbc` on the contract answers its
implementation, `0xba5fe23f8a3a24bed3236f05f2fcf35fd0bf0b5c` on 2026-10-13; a different address means it was
upgraded. Re-check its controls after any upgrade: `eth_call` of `paused()` (`0x5c975abb`) and of
`isBlacklisted(address)` (`0xfe575a87`, any address) both revert today, and an answer means the token can now refuse a
transfer as Ethereum USDC can, named or held as above.

## 1. Add {#add}

On **Networks**, press **Add**, then **Add token** (or **Add token** on **Assets**). It takes
`custom:blockchains.configure`, which the operator role holds. Choose the network and paste the contract (on Solana
the mint). The console asks the token itself for its decimals, symbol and name through the network's own node; choose
the ledger coin it settles as and give a reason. Supported standards are `evm_erc20`, `tron_trc20` and `solana_spl`.
Token-2022 mints are refused by name. XRPL and Bitcoin have no token the dialog can describe: an XRPL issued currency
is an issuer and a currency code, not a contract a node describes, and Bitcoin has no tokens.

It lists nothing and names the cause when the contract cannot be read: no node is configured for the network, the
node serves another network, no token answers at the address, or the node did not answer. Fix the cause and add it
again.

Adding publishes a new list of the network's assets, every asset already live plus this one, and creates the token
with deposits and payouts off. Adding it twice is safe: the second answer says it was already added and publishes
nothing. It never holds up a block the scanner is writing: while it runs, the scanner starts no new block, the block
in flight finishes, adding waits up to five seconds for it, and the scanner carries on at its first tick after, at
most ten seconds later on EVM and three on Tron. A lost race (a lock wait that ran out, a deadlock, or another
listing that published after it began) rolls it back whole and it runs again after a short random pause, up to three
attempts. A busy network is no reason to retry by hand. Only an answer that says it gave up after three attempts, or
that the scanner held its lease (one block read outlasted the five seconds), needs adding again.

## 2. Enable {#enable}

Only once you are satisfied the token is what it claims to be: in the **Assets** panel of its network's page (Networks,
then the network), **Enable** the pending token, choose Deposits, Payouts or both, and say how you verified it
(explorer, issuer, ticket) and why it is safe to turn on.

Grant only the capabilities you mean. One left off is turned on later with the token's switch in the same panel
([Turning a token off](#turning-a-token-off)). Sweeping is not granted here: see
[Sweep policies](money-lanes.md#sweep-policies). Enabling reads the network's own scanned position and records it as
the verification point, so the token always carries the real chain position it was approved at.

It refuses a token that was never added, one already active, one that is quarantined or rejected (adding it again
changes nothing), and a network that is halted or has scanned nothing yet.

A second active token of one coin on a network, such as a second USDT, is refused until you tick **Beside the active**
for it: a deposit of either reaches merchants as that coin.

Adding already reads the token, so a payment of it to a customer address that did not request it, made while you were
verifying, is recorded and credited to nobody. Within a minute of enabling, the deposit reconciliation raises each
such address as an `UnrequestedArrivalsOpen` case; decide it in Cases (Arrivals).

No restart, and the network never closes. Adding moves the network's scanner to the new list in its own transaction,
and the running scanner loads the new token before it reads its next block, so no block after the listing is read
without it. The API takes payouts and new addresses on that network throughout. Payouts already queued keep the list
they were created under and are paid: a list only adds assets. Sweeps queued before it finish the same way. If the
scanner cannot load the new list, its live task fails every tick (the log says `could not adopt`, and
LaneFailingEveryCycle pages) and the network's deposits wait until it can. A customer address made before the listing
keeps the assets it asked for; its history is read against the newer list, which holds them all.

## Verifying {#verifying}

```sql
SELECT state, deposit_enabled, withdraw_enabled,
       (SELECT enabled FROM chain_sweep_policies WHERE chain_asset_id = '<id>') AS sweep_enabled,
       verified_position, verification->>'source'
  FROM chain_assets WHERE id = '<id>';

SELECT actor_id, action, occurred_at, metadata->>'reason'
  FROM audit_events WHERE target_id = '<id>' ORDER BY occurred_at;
```

`GET /api/v1/assets?network=<code>` lists the token with deposits and payouts on once it is enabled. In the console
the token is in the **Assets** panel of its network's page, where a pending token is enabled and an active token's
deposits and payouts are switched, and on its coin's page; its listing and enabling are in the Audit log.

## From the operator API {#operator-api}

The console runs these three operator routes, each under `admin:chains` and each audited. A script can describe a token;
adding and enabling take the console's audit row of the change (`console_audit_event_id`), so a key alone cannot list or
enable one ([HTTP reference](../reference/http.md)). **Decimals come from the contract**: the route asks the token
itself and refuses a request that disagrees.

1. **Describe.** `GET /api/v1/networks/{network_id}/assets/describe?contract=<address>` answers the token's decimals,
   symbol and name, the normalised contract, the asset id adding it would give, and whether this install already
   lists it. It writes nothing. A network no running scanner can read answers 409 `no_describer`, an address with no
   token 409 `not_a_token`, a node that does not answer 503. A Token-2022 mint is refused with 409
   `unsupported_standard`.
2. **Add.** `POST /api/v1/networks/{network_id}/assets` with `contract`, `coin`, `decimals` and `reason`. Decimals
   that differ from the contract's answer 409 `decimals_mismatch`, and nothing is published. A token already listed
   answers 200 with `already_admitted: true`; a new list answers 202 `status: adopted`. A scanner that held its lease
   for the five seconds answers 409 `scanner_busy`, a halted network 409 `checkpoint_halted`.
3. **Enable.** `POST /api/v1/networks/{network_id}/assets/{asset_id}/enable` with `deposit`, `withdraw`,
   `verification_source` and `reason`, at least one capability on. 409 `checkpoint_unusable` means the network has
   scanned nothing yet or is halted; a token never added is 404, one already active 409 `already_active`, a quarantined
   or rejected one 409 `asset_not_pending`. `confirm_same_coin: true` enables a token beside an active one of its coin;
   without it that answers 409 `coin_already_active`.

Every refusal answers the API's error envelope: a stable `error.code` and a sentence, `error.message`, saying what to
do.

## Turning a token off {#turning-a-token-off}

An active token's **Deposits** and **Payouts** switches, in the Assets panel of its network's page, turn either off
and on again with a reason (the same `custom:blockchains.configure`; each change records `chain_asset.capability` in
the Audit log). The network's own coin has no switches: it pays every fee there. To stop every send at once, payouts,
sweeps and gas top-ups, use **Hold sends** on Payouts.

- **Deposits off.** No new address may ask for the token. An address made for every asset keeps taking it only if it
  already received it, and an address that asked for it keeps taking it, so their payments still credit and sweep. A
  payment of it to any other customer address is held as an unrequested arrival in Cases: accept it once deposits are
  on again, or dismiss it.
- **Payouts off.** New payouts of it are refused, and queued ones wait for an operator (the API names them
  `needs_operator`) until it is turned on again or each is failed. It refuses, changing nothing, while a payout of the
  token is being signed: try again once it is sent.

There is no door that removes a token. Closing one for good is a quarantine decision with its own consequences for
payouts in flight, and it is not built: it takes an operator with the schema owner's access, who sets
`chain_assets.state` by hand and records why in `audit_events` in the same transaction.
