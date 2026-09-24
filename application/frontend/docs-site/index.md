# Overview

Fiatless is a crypto payment gateway you run yourself. Your server gives each customer an address, hears when money arrives, and pays out from the treasury.

Creating an address or a payout answers `202` at once. The result arrives later as a signed event, and a read always shows the current state.

<StatusRail family="transaction" />

<StatusRail family="withdrawal" />

## Start

| Step | Call or event |
|---|---|
| 1. [Create a customer address](/customer-addresses) | `createWallet` |
| 2. [Receive a payment](/payments) | `transaction.confirmed` |
| 3. [Check the balance](/payouts#balances) | `listBalances` |
| 4. [Send a payout](/payouts) | `createWithdrawal` |

The [quickstart](/quickstart) runs these steps with curl.

Fiatless covers Bitcoin, EVM chains, TRON, Solana and XRPL. Your install decides which networks are on: see [Networks and assets](/networks-and-assets).
