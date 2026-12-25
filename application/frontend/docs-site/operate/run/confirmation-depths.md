---
title: "Confirmation depths"
---

# Confirmation depths

How many confirmations each network waits for before a deposit is credited or a payout is settled.

## Defaults {#defaults}

| Network | Default | Why |
|---|---|---|
| Ethereum, Sepolia | 64 | A block is final after about 64 slots, 13 minutes |
| BSC, BSC testnet | 12 | A block is final 3 deep; 12 is about 5 seconds |
| Any other EVM network | 12 | No default fits every chain: read the chain's own finality |
| Tron, Nile | 25 | A block is final about 19 deep |
| Bitcoin | 6 | One more than `BITCOIN_CANONICAL_MAX_REORG_DEPTH` (5), the deepest rewind the scanner follows |
| Solana | 8 | About 3 seconds of slots |
| XRPL | Validated ledger | A validated ledger is final |

**Do not go below a chain's finality** (Ethereum 64, BSC 3, Tron 19). A reorg could then take back a deposit you have
credited, or a payout that settled. Before an EVM network you added takes deposits, set its count from its chain's
finality. A chain with blocks faster than a second, such as Base, needs at least 64
([EVM nodes](../connect/evm-nodes.md#rate-and-latency)).

## Changing a depth {#rotate-a-policy}

On the network's page, change its confirmation policy: a count from 1 to 1000, and a reason. It takes
`custom:confirmation_policy.configure`, which `security_admin` holds, and a code from your authenticator app. The
scanner applies it from its next block, with no restart.

A higher count also applies to the transactions that still confirm. A lower one applies only to those found later. What
is confirmed stays confirmed. To undo a change, change the count back; never edit a policy row by hand.

On Bitcoin the count must stay above `BITCOIN_CANONICAL_MAX_REORG_DEPTH`, and the page refuses one that does not.
