# Overview

Fiatless is a crypto payment gateway you run yourself. Your server gives each customer an address, hears when money arrives, and pays out from the treasury.

Creating an address or a payout answers `202` at once. The result arrives later as a signed event, and a read always shows the current state.

<StatusRail family="transaction" />

<StatusRail family="payout" />

## Start

| Step | Call or event |
|---|---|
| 1. [Create a customer address](./customer-addresses.md) | `createWallet` |
| 2. [Receive a payment](./payments.md) | `transaction.confirmed` |
| 3. [Check the balance](./payouts.md#balances) | `listBalances` |
| 4. [Send a payout](./payouts.md) | `createPayout` |

The [quickstart](./quickstart.md) runs these steps with curl.

Fiatless covers Bitcoin, Ethereum mainnet and its L2s such as Arbitrum, Base, Optimism and Linea, other EVM chains such as BNB Smart Chain and Polygon, TRON, Solana and XRPL. Solana support is early. Your install decides which networks are on: see [Networks and assets](./networks-and-assets.md).

To run an install yourself, the [operator docs](./operate/index.md) start one in one command.
