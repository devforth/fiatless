---
title: "Confirmation depths"
---

# Confirmation depths

How many confirmations each network waits for before it credits a deposit or settles a payout, and how to change it.
The rules are the same on mainnet and testnet.

## Defaults {#defaults}

At a network's first start the install writes its confirmation policy at the depth its setting names, or at the
default:

| Network | Default | Setting | Why |
|---|---|---|---|
| Ethereum, Sepolia | 64 | `ETHEREUM_CANONICAL_CONFIRMATIONS` | Ethereum finalizes a block about two epochs (64 slots) after it, about 13 minutes |
| BSC, BSC testnet | 12 | `BSC_CANONICAL_CONFIRMATIONS` | Fast finality makes a block final once its child is justified, 3 deep; 12, about 5 seconds, leaves margin |
| A network added from the console | 12 | `EVM_CANONICAL_CONFIRMATIONS` | No default fits every chain: read the chain's own finality |
| Tron, Nile | 25 | `TRON_CANONICAL_CONFIRMATIONS` | Tron solidifies a block about 19 deep; 25 leaves margin |
| Bitcoin | 6 | `BITCOIN_CANONICAL_CONFIRMATIONS` | Above `BITCOIN_CANONICAL_MAX_REORG_DEPTH` (5), the deepest rewind the scanner follows |
| Solana | 8 | `SOLANA_CANONICAL_CONFIRMATIONS` | About 3 seconds of slots |
| XRPL | Validated ledger | none | A validated ledger is final |

Write an EVM or Tron setting in plain decimal digits, from 1 to 1000 (10000 on Tron). A value written any other way
(`012`, `0x40`, `+64`) or out of range leaves that network out at start, and `/readyz` names the setting to an
`admin:metrics` key. A setting
only seeds the network's first policy: once written, the stored policy governs and the setting changes nothing.

Any count from 1 up is accepted. A count below a chain's finality (Ethereum 64, BSC 3, Tron 19) lets a reorg take
back a deposit that was already credited, and a payout already settled: choose it knowing that. A network added from
the console has no built-in figure, so read its chain's finality and set its count before it takes deposits; a chain
whose blocks come faster than a second, such as Base, needs at least 64 so its scanner's runs stay inside the count
([EVM nodes](../connect/evm-nodes.md#rate-and-latency)).

## Changing a depth {#rotate-a-policy}

On any deployment, open the network's page (Networks, then the network) and change its confirmation policy: give the new
count, 1 to 1000, and a reason. It takes `custom:confirmation_policy.configure`, which `security_admin` holds, and is
audited; saving asks for a code from your authenticator app. The change writes the network's next policy version and
moves the network to it in one transaction; a running scanner applies it from its next block, with no restart.
A higher count also applies to the transactions still confirming; a confirmed one stays confirmed. A lower count applies
only to later detections. The operator API's `POST /api/v1/networks/{network_id}/confirmation-policy` (`admin:chains`)
takes a change only with the console's audit row of it, so a key alone cannot change a depth.

A policy version never changes and is never deleted. To undo a change, change the count back: that writes the next
version too. Never edit a policy row by hand.

For Bitcoin, keep the count above `BITCOIN_CANONICAL_MAX_REORG_DEPTH`, the deepest rewind its scanner follows: the
page refuses a count at or below it. Raise the count rather than lower the depth.
