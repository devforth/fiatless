---
title: "Tokens"
---

# Tokens

How to list a token and turn its deposits and payouts on or off. Each network's own coin comes with the network; you
list every token yourself. XRPL and Bitcoin have none.

## Before you start {#before-you-start}

**Check the contract address on the issuer's own page.** A listed token cannot be removed or edited, and an enabled one
is accepted and paid out at once, on mainnet too.

| Network | Token | Contract | Decimals |
|---|---|---|---|
| Tron | Tether USD (USDT) | `TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t` | 6 |
| Ethereum | Tether USD (USDT) | `0xdAC17F958D2ee523a2206206994597C13D831ec7` | 6 |
| Ethereum | USD Coin (USDC) | `0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48` | 6 |
| BSC | Tether USD (USDT) | `0x55d398326f99059fF775485246999027B3197955` | 18 |
| BSC | USD Coin (USDC) | `0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d` | 18 |

**List only a plain token.** One that takes a fee from each transfer, or whose balances change by themselves (rebasing
or interest-bearing), is not supported: the ledger would never match the chain. Token-2022 mints on Solana are refused.

### Issuer controls {#issuer-controls}

Tether can freeze an address or pause USDT on Tron and Ethereum, and Circle its USDC on Ethereum. The coin's payouts
then fail as `token_refuses_the_transfer` or `token_refuses_the_treasury`, and its sweeps wait until the coin accepts
them again ([A payout that failed by itself](../alerts/payouts.md#failed-payouts)). The two BSC tokens had no such
control on 2026-10-13, but BSC USDC can be upgraded to have one.

## 1. Add {#add}

Press **Add token** on **Networks** or **Assets**. Choose the network, paste the contract (on Solana, the mint), choose
the coin it settles as, and give a reason. It takes `custom:blockchains.configure`. The console reads the decimals,
symbol and name from the contract itself, through the network's node.

The token is now listed, with its deposits and payouts off. Adding it twice is safe. If it is refused, the answer names
the cause: fix that and add it again.

## 2. Enable {#enable}

In the **Assets** panel of the network's page, press **Enable** beside the token. Choose Deposits, Payouts or both, say
how you checked the contract, and give a reason. The network must be running and its scanner not halted.

Every customer address of the network then takes the token, with no restart. What the addresses received between adding
and enabling is credited too. What they received before you added it shows as a
[deposit gap](../alerts/deposits.md#depositgapsopen), which you credit there.

A second token of the same coin on one network, such as another USDT, needs a tick at **Beside the active**: merchants
see a deposit of either as that coin.

Then set its [sweep policy](money-lanes.md#sweep-policies), if it has no default.

## Verifying {#verifying}

The token's row in the **Assets** panel shows its deposits and payouts, and `GET /api/v1/assets?network=<code>` lists
it. The Audit log holds who added and enabled it, and why. A script can only read a token's details: adding and enabling
take the console.

```sql
SELECT state, deposit_enabled, withdraw_enabled,
       (SELECT enabled FROM chain_sweep_policies WHERE chain_asset_id = '<id>') AS sweep_enabled,
       verified_position, verification->>'source'
  FROM chain_assets WHERE id = '<id>';

SELECT actor_id, action, occurred_at, metadata->>'reason'
  FROM audit_events WHERE target_id = '<id>' ORDER BY occurred_at;
```

## Turning a token off {#turning-a-token-off}

Use the token's **Deposits** and **Payouts** switches in the Assets panel, with a reason. The network's own coin has
none. To stop every send at once, use **Hold sends** on **Payouts**.

- **Deposits off** tells merchants to stop offering the token. A payment that still arrives is credited and swept.
- **Payouts off** refuses new payouts of it. Queued ones wait until you turn it on again or fail them. It is refused
  while a payout of the token is being signed: try again once it is sent.
