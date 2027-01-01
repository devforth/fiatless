---
title: "Payouts and sweeps"
---

# Payouts and sweeps

How payouts and sweeps are switched on, approved, limited and funded.

## The switches {#switches}

Payouts are off until you turn them on, one switch per chain family:

| Setting | Pays out on |
|---|---|
| `EVM_OUTBOUND_ENABLED` | Ethereum, BSC and any other EVM network |
| `TRON_OUTBOUND_ENABLED` | Tron: TRX and TRC-20 tokens |
| `BITCOIN_OUTBOUND_ENABLED` | Bitcoin |
| `SOLANA_OUTBOUND_ENABLED` | Solana |
| `XRPL_OUTBOUND_ENABLED` | XRPL |

The api reads them at start, so [recreate it](../install/configuration.md#apply-a-change) after a change. Sweeps, which
move deposits from customer addresses to the treasury, have no setting: **Auto sweep** on each network's page is their
only switch.

## Payout approval {#payout-approval}

A payout can wait for a person before it is sent. Choose when on the console's **Payout approval** page:

| Mode | What waits |
|---|---|
| Auto within limits (the default) | A payout that would pass a limit below, and one of a coin with no fresh USD price |
| All manual | Every payout |
| Off | Nothing |

A [held payment](../../held-payments.md) the merchant sends to an address counts as a payout of its amount: it shares the
limits, and waits the same way when it would pass one. The console lists all of them under **Held payments**. Those that
wait have two buttons there, for whoever may approve a payout:

- **Release**, when the merchant accepts the payment: the next sweep takes what is still at the customer's address to the
  treasury. After a restored backup the money may have left before, this payment's or another one's. The dialog says so
  when Fiatless knows it already. If the release finds it out, the payment then reads **Released**, **Money left the
  address**. The merchant is told the same and goes by its own record before it credits the customer. It may ask you to
  [compare the address's balance](./backups-and-recovery.md#compare-a-held-payment).
- **Send…**, when it does not: the money goes to the address you type. On a payment over a limit the button is
  **Approve…**, and the money goes to the address the merchant named. The network's own coin, such as ETH, TRX or BTC,
  arrives less the network fee, and XRP also less any reserve the customer's address must keep. For SOL and for a token
  the treasury pays the fee.

Neither can be taken back, and the merchant hears of both. No limit applies to what you send yourself, and it takes
[a code](access.md#a-code-for-each-change). A send goes out from the customer's address, as a sweep does: the network's
page lists it among the sweeps as **Held payment sent to an address**, and **Transactions** marks its address
**Held payment**.

The limits are in USD and count only the payouts that went out without approval. USDT and USDC count as 1 USD
([which ones](#one-usd-tokens)). Any other coin needs a fresh price, so without [rates](../connect/rates.md) its payouts
all wait.

| Limit | Default |
|---|---|
| To one address in 24 hours | 5,000 USD |
| In all, in one hour | 10,000 USD and 60 payouts |
| In all, in 24 hours | 25,000 USD and 500 payouts |
| To new addresses in 24 hours | 1,000 USD |

An address stops being new once a person approved a payout to it, or 3 days after a payout to it confirmed. A coin whose
price sources changed in the last 24 hours, or whose price fell more than 25% in that time, waits too.

A waiting payout shows **To approve** on **Payouts**, and its page says why. **Approve** sends it; **Reject** fails it
with `rejected_by_operator`. Until then nothing is reserved or sent. The merchant hears `payout.needs_approval`, then
`payout.queued` or `payout.failed`. Approving takes `custom:withdrawals.approve`, which `security_admin` and `approver`
hold; changing the mode and the limits takes `custom:payout_limits.configure`, which only `security_admin` holds. Both
ask for [a code](access.md#a-code-for-each-change).

The database checks each payout by the same rules. So someone who took the api's database password cannot approve a
payout or change the limits. They could still write a false USD value; the limits on the number of payouts hold even
then.

## Payout fee policies {#payout-policies}

Each payout and sweep pays its network's fee within limits you set. One priced above a limit waits unsigned, and nothing
is spent, until the fee falls or you raise the limit
([PayoutsOverTheFeeLimit](../alerts/payouts.md#payoutsoverthefeelimit)).

| Network | Limit | Default |
|---|---|---|
| Ethereum, Sepolia | **Fee limits**, under **Details** on the network's page | 800,000 gas, 50 gwei, 0.005 ETH a payout |
| BSC, BSC testnet | **Fee limits**, under **Details** on the network's page | 200,000 gas, 5 gwei, 0.001 BNB a payout |
| [Any other EVM network](../connect/evm-nodes.md#dynamic-networks) | **Fee limits**, under **Details** on the network's page | None: it pays and sweeps nothing until you set them |
| Tron | `TRON_OUTBOUND_FEE_LIMIT_SUN` | 15 TRX a token payout. A USDT payout signs about 13.25 TRX at 100 sun an energy |
| Bitcoin | `BITCOIN_OUTBOUND_MAX_FEE_RATE` | 500 sat/vB |
| XRPL | `XRPL_OUTBOUND_FEE_DROPS`, the fee each send pays | 20 drops |
| Solana | None | 5,000 lamports a signature |

A change on a network's page asks for a code, applies at the api's next start and raises
[SecurityControlChanged](../alerts/payouts.md#securitycontrolchanged). A new release does not change limits that are
already stored. An EVM payout that needs more gas than the limit fails. While a payout waits, the treasury must hold the
most that payout may spend as its fee, besides its amount.

On Ethereum [from 26 January 2027](../connect/evm-nodes.md#ethereum-january-2027), 0.005 ETH covers an ETH payout to a new
address up to a base fee of about 10 gwei, and the dearest token we priced up to about 3.4 gwei. Above that the payout
waits. The gas limit also bounds what a payout to a contract, or a hostile token, can burn while gas is cheap.

## Sweeps {#sweep-policies}

An asset is swept once it has a sweep policy and its network's **Auto sweep** is on. A policy is two amounts on the
network's page: an address is swept once it can send more than the first, and leaves the second behind. Both are in whole
units: `0.05` on ETH is 0.05 ETH. These assets have a policy from the start, which leaves nothing behind:

| Network | Native coin | Tokens |
|---|---|---|
| Ethereum, Sepolia | 0.01 ETH | USDT and USDC: 50 |
| BSC, BSC testnet | 0.05 BNB | USDT and USDC: 20 |
| Tron, Nile | 50 TRX | USDT and USDC: 20 |
| Solana, devnet | 0.05 SOL | USDC: 10 |
| XRPL | 20 XRP | |

Any other asset waits until you set its policy. Set the native coin's first, since it pays the tokens' fees. A change
applies at the next pass, with no restart. **Sweep now** starts a pass at once; an interval on the network's page makes
the passes rarer.

- **Token sweeps need gas.** On EVM and Tron the treasury first sends the address its fee, then the token moves. Keep
  native coin in the treasury ([SweepsWaitingForNativeFunds](../alerts/sweeps.md#sweepswaitingfornativefunds)).
- **An address used before Fiatless** is credited, but never swept by itself
  ([UsedBeforeFiatless](../alerts/history.md#usedbeforefiatless)).
- **An address with [a held payment](../../held-payments.md)** is not swept, in any coin, until the merchant releases the
  payment. **Sweep now** counts it as waiting for the shop; on Bitcoin it gives no reasons. One the merchant sends to an address
  goes with its network's sweeps, but needs no sweep policy, no minimum and no **Auto sweep**.
  A token's send is paid by the treasury, however small the payment is.
- **Bitcoin** has no policies. It sends its customers' coins to the treasury together, once at least
  `BITCOIN_SWEEP_MINIMUM_SAT` (100,000 sat) would arrive. Its **Auto sweep** cannot be off while its payouts are on.
- **On XRPL and Solana** some coin must stay: a sweep never takes an XRP address below the ledger's reserve, and on
  Solana what you leave behind is 0 or at least 0.00089088 SOL.

## The treasury {#treasury}

Payouts are paid from the network's treasury alone, the first address of its seed. **Receive** shows the address and a
QR code. Fund it before the first payout, with the native coin for the fees too. Sweeps then refill it.

On an EVM network the ledger counts the treasury's money only after a first **Count**. Once you have funded an asset,
press **Count…** or **Start counting…** beside it on the network's page, wherever one of them shows. Later top-ups count
by themselves. Count before anyone pays a payout by hand: until then Fiatless does not notice such a payment, and can
still send that payout or an equal one. The same holds on any other network while its page says that top-ups do not count
by themselves yet.

## How fast the lanes go {#lane-pace}

Each replica of the api sends and settles at most:

| Family | Sends | Settles |
|---|---|---|
| Tron, Solana, XRPL | One every 5 seconds | One every 15 seconds, about 5,760 a day |
| EVM, all networks together | One every 10 seconds | One every 30 seconds, about 2,880 a day |
| Bitcoin payouts | One every 10 seconds | One every 30 seconds, about 2,880 a day |

Payouts and sweeps each send at this pace, and share the settling. Past it, payouts confirm later and later. More
replicas add up, except on EVM: each address sends its next transaction only once the last one is settled. On Ethereum,
at 64 confirmations, that is about 100 sends a day from the treasury, the gas for token sweeps included.

## Payouts that may have reached the network {#signed-payouts}

Fiatless keeps the exact bytes of everything it signs. It signs a payout again only when the first transaction can no
longer land, so nothing is paid twice.

- **EVM:** if the node lost it, the same bytes are sent again.
- **Tron, Solana, XRPL:** once it has expired unseen, the payout is signed again, or fails when its attempts are spent.
- **Bitcoin:** if the node dropped it, you send its bytes by hand
  ([PayoutNotOnChain](../alerts/payouts.md#payoutnotonchain)).

A payout set aside for a person keeps its money reserved, and closes by itself if its transaction lands. The
[payout alerts](../alerts/payouts.md) say what to do in each case.

## Rare cases {#rare-cases}

### Which USDT and USDC count as 1 USD {#one-usd-tokens}

The payout limits know them by contract, never by name:

| Network | Counted as 1 USD |
|---|---|
| Ethereum, BSC, Solana | USDT and USDC (on BSC, the Binance-Peg tokens) |
| Tron | USDT |
| Sepolia, Solana devnet | Circle's test USDC |
| Nile | The test USDT `TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf` |

Any other USDT or USDC needs a fresh price, or its payouts wait. If one of them loses its peg, the limits still count it
as 1 USD: choose **All manual** until it is back.

### Fees on OP-stack networks {#op-stack-fees}

On Base, Optimism and the like a transfer also pays an L1 fee, which can still rise after signing. A payout charged more
than it held settles, and opens a `fee_hold_overrun` incident on Home with the excess. Acknowledge it. If they keep
coming, raise the base fee percent under **Fee limits**, Estimation.
