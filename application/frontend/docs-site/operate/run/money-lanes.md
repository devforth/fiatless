---
title: "Payouts and sweeps"
---

# Payouts and sweeps

Payouts and sweeps: their switches, their fee policies, the treasury they draw on, and how a payout that may have
reached the network is followed. Everything here works the same on mainnet and testnet.

## The switches {#switches}

Payouts are off until you turn them on, one switch per chain family, read at start:

| Setting | Pays out on |
|---|---|
| `EVM_OUTBOUND_ENABLED` | Ethereum, BSC and any other EVM network |
| `TRON_OUTBOUND_ENABLED` | Tron: TRX and TRC-20 tokens |
| `BITCOIN_OUTBOUND_ENABLED` | Bitcoin |
| `SOLANA_OUTBOUND_ENABLED` | Solana |
| `XRPL_OUTBOUND_ENABLED` | XRPL |

Sweeping, the move of deposits from customer addresses into the treasury, takes no setting: it runs on every network,
and the network's **Auto sweep** on its page is its only off ([Sweeps](#sweep-policies)). A switch changed in the
settings applies once the api is recreated with them.

Payouts draw on the network's treasury alone. Until sweeps have moved deposits there, fund it yourself, the native
coin that pays the fees included ([The treasury](#treasury)).

## Payout approval {#payout-approval}

Whether a payout waits for a person before its lane may send it. Set it on the console's **Payout approval** page
(System); the next payout follows it, and a payout already waiting keeps waiting.

| Mode | What waits |
|---|---|
| Auto within limits | A payout that would pass a limit below. For a coin other than USDT and USDC, also one with no fresh USD price, one whose price sources changed in the last 24 hours, and one whose price is more than 25% below the highest its payouts had in that time. The shipped mode. |
| All manual | Every payout. |
| Off | Nothing. |

The limits are in USD and count only the payouts that went out without approval. USDT and USDC count as 1 USD
([Rare cases](#one-usd-tokens)). Other coins need a fresh price, or the payout waits. Sweeps and gas top-ups never count.

| Limit | Shipped |
|---|---|
| One destination address over the last 24 hours | 5,000 USD |
| The install over the last hour | 10,000 USD and 60 payouts |
| The install over the last 24 hours | 25,000 USD and 500 payouts |
| Addresses the install has not paid before, over the last 24 hours | 1,000 USD |

An address is new until a person approved a payout to it, or until a payout to it confirmed 3 days ago (the days are
a setting on the page too), so a few small payouts cannot make an address known for a large one. A payout this holds
waits with a reason that starts `new address`; a payout to a known address never waits for it.

Each create under Auto takes one lock for the whole install, so payouts that arrive together are counted one after
another: five payouts of 4,000 USD under the 10,000 USD hour send two and hold three.

The database decides each payout again as it is written, under that lock and by the same count, so the api's own
database password alone cannot queue a payout under All manual, one with no USD value, or one past a limit at the USD
value it is written with. That value is the one the api writes, so against that password only the counts of payouts an
hour and in 24 hours are sure to bind. Only a person's **Approve** queues a held payout, and only a person's save on this
page changes the mode or the limits: the database looks for the console's audit row of that decision, which only the
console can write. An approval counts only for the payout it was given to: that password cannot put another payout in its
place. A gas top-up waits for no approval, so the treasury signs one only to a customer address your seed derives
([DepositKeyDerivesAnotherAddress](../alerts/sweeps.md#depositkeyderivesanotheraddress)).

A held payout shows **To approve** on the Payouts page and in the Payouts badge, and its page says which limit held it.
**Approve** sends it like any other payout; **Reject** fails it with `rejected_by_operator`. Nothing is reserved or sent
while it waits, and the merchant hears `payout.needs_approval`, then `payout.queued` or `payout.failed`. Both doors need
the `custom:withdrawals.approve` permission, which security_admin and approver hold. The page needs
`custom:payout_limits.configure`, which only security_admin holds. Each approval and save asks for a code from your
authenticator app, and for an approval the code's dialog names the amount, the asset and the address
([A code for each change](access.md#a-code-for-each-change)); a rejection asks none, since it sends nothing. Every
change is in the audit log with the person and the reason. While a restored database's recovery is open, no payout is
approved or rejected.

USD prices come from the rate collector (`RATES_ENABLED`, see [Rates](../connect/rates.md)). With it off no price is
fresh, so under Auto only USDT and USDC payouts go out without a person; Home says so. Another coin with no price
sources, such as a test token, always waits under Auto.

Four alerts watch it: the last 24 hours' payouts without approval past 85% of the daily limit
([PayoutsNearTheDailyLimit](../alerts/payouts.md#payoutsnearthedailylimit)), a payout that waits over an hour for
approval ([PayoutWaitsForApproval](../alerts/payouts.md#payoutwaitsforapproval)), approvals past ten times the daily
limit in a day, and one person approving 5 or more payouts in 10 minutes.

The operator API: `GET` and `POST /api/v1/admin/payout-approval`, `POST /api/v1/admin/payouts/{id}/approve` and
`/reject`, each under `admin:chains`.

## Payout fee policies {#payout-policies}

Each payout and each sweep pays its network's fee within limits you set. Nothing is signed past them: a send priced
above a limit waits, unsigned and uncharged, until the fee falls or the limit is raised
([PayoutsOverTheFeeLimit](../alerts/payouts.md#payoutsoverthefeelimit)).

**EVM networks** pay within each network's fee limits: the most gas one transfer may sign, the most a gas unit may cost
and the most one payout may spend. Ethereum and Sepolia start at 200,000 gas, 50 gwei and 0.005 ETH; BSC and its testnet
at 200,000 gas, 5 gwei and 0.001 BNB. A USDT or USDC payout signed about 86,000 gas at most (measured 2026-11-12). A
network you add starts at the limits [its settings](../connect/evm-nodes.md#dynamic-networks) give: there is no default,
because a ceiling in one chain's units blocks or overspends on another. Review and change them on the network's page
(**Fee limits**, Change); a change applies at the next start of the api. Saving asks for a code from your authenticator
app. Under **Estimation** the same form sets how a fee is estimated, each as a percent: the gas limit of the node's
estimate (120 to start), the base fee of the latest block's (200), and the slow, normal and fast priority fee of the
node's suggestion (100, 120 and 150). The backend's fee-policy route takes a change only with the console's audit row of
it. Each change is a new revision; none is edited. A network without valid limits keeps crediting deposits and pays and
sweeps nothing: its page says Not set, and `/readyz` names it under `money_lanes` to an `admin:metrics` key.

A payout whose gas passes the gas limit fails. One priced past either fee limit waits until the fee falls. Every
payout waits until the treasury holds the most one payout may spend besides it.

On an OP-stack network (Base, Optimism and the like) a transfer also pays an L1 data fee, which follows L1 after
signing, so no hold can bound it. Each payout and sweep holds it inside its most-it-may-spend; one the chain charged
past its hold still settles, at the fee charged, and opens a treasury incident of kind `fee_hold_overrun` on Home with
the excess. Acknowledge it once reviewed. Overruns that recur mean the headroom is too thin: raise the network's base
fee under **Fee limits**, Estimation.

**Tron** signs each TRC-20 payout with a fee limit of what its transfer can burn at today's energy price: the dearer
of its own simulation and a transfer into a new holder, at the energy factor the token can reach before the payout
expires. `TRON_OUTBOUND_FEE_LIMIT_SUN` caps it (15,000,000 sun, 15 TRX, unless set). USDT stands at the highest
factor: a payout signs 132,499 energy, about 13.25 TRX at 100 sun an energy, so the default covers it up to 113 sun
an energy. Each payout holds the cap plus 400,000 sun of bandwidth, and at least 1,100,000 sun.

**XRPL** pays `XRPL_OUTBOUND_FEE_DROPS` on each payout and sweep (20 drops unless set; the base fee is 10). Raise it
when the node's fee floor rises under load.

**Bitcoin** asks its node for a rate that confirms within `BITCOIN_OUTBOUND_CONFIRMATION_TARGET` blocks (6). Below
`BITCOIN_OUTBOUND_MIN_FEE_RATE` (2 sat/vB) the rate is raised to it; above `BITCOIN_OUTBOUND_MAX_FEE_RATE` (500 sat/vB)
the payout is refused rather than paid, since an estimate that far out means a misconfigured or lying node.

**Solana** pays the base fee, 5,000 lamports a signature, with no setting.

## Sweeps {#sweep-policies}

A deposit at a customer address is swept into the network's treasury once its asset has a sweep policy and the
network's **Auto sweep** is on (the network's page). Off keeps every policy, so on restores them; turning it on also
writes the network's default policies at once, the native coin's first. While Auto sweep is off,
[DepositsNotSwept](../alerts/sweeps.md#depositsnotswept) leaves the network out, since it sweeps nothing on purpose.

A policy is two amounts per asset, set on the network's page: the minimum a customer address must hold before it is
swept, and the amount left behind. Both are in whole units of the asset, not its smallest unit: 0.05 on ETH is 0.05
ETH, and 10 on USDT is 10 USDT. A value with more decimal places than the asset has is refused. The native coin's
policy comes first, because it pays the token transfers' fees, and it cannot be removed while a token policy of its
network remains. On Solana the native amount left behind is 0 or at least 0.00089088 SOL, which covers the rent-exempt
minimum (0.0003296 SOL on 2026-12-16); on XRPL a sweep never moves XRP below the account's reserve, read from the
ledger. Each change takes a reason of 1 to
200 printable characters and is audited.

A policy set, changed or switched off applies at the planner's next pass, with no restart. A sweep already queued
keeps the amounts it was planned with; the next pass plans the asset's other addresses under the new policy, reading
each from the node, so a change over many addresses takes as many passes as the node's rate needs.

An asset nobody set a policy for sweeps by its default, sized against the worst fee its sweep pays; a test network
takes its mainnet's figures. Any other asset waits until you set its minimum.

| Network | Native coin | Tokens | Left behind |
|---|---|---|---|
| Ethereum, Sepolia | 0.01 ETH | USDT and USDC: 50 | 0 |
| BSC, BSC testnet | 0.05 BNB | USDT and USDC: 20 | 0 |
| Tron, Nile | 50 TRX | USDT and USDC: 20 | 0 |
| Solana | 0.05 SOL | USDC: 10 | 0 |
| XRPL | 20 XRP | none | 0 |
| Any other EVM network | none | none | |

**Pace.** Auto sweep opens a pass for an asset on the lane's own tick, or, once you set an interval on the network's
page (1 to 10,080 minutes), only when its newest pass started that long ago. **Sweep now** opens a pass at once,
whatever the interval.

**Which addresses.** An address is swept automatically only when it had no activity on its network when Fiatless
made it. One that had, a seed's address used before Fiatless, is credited as usual, marked **Used before Fiatless**,
and never swept automatically: move its coins by hand. An address is also swept only once its history is read and
certified ([History](../alerts/history.md)).

**Token sweeps and gas.** On EVM and Tron a token sweep needs the native coin at the address to pay its fee: the lane
first sends a gas top-up from the treasury, a send of its own, then the token
([SweepsWaitingForNativeFunds](../alerts/sweeps.md#sweepswaitingfornativefunds)). A Solana sweep needs none: the
treasury pays the fee in the same transaction.

**Bitcoin** consolidates its customer coins into the treasury by its own minimum, `BITCOIN_SWEEP_MINIMUM_SAT`
(100,000 sat unless set), with no policy rows. Bitcoin payouts spend only the treasury, which consolidation alone
fills, so while `BITCOIN_OUTBOUND_ENABLED` is on the console refuses to turn its Auto sweep off. Turned off, it opens
no new consolidation from the lane's next scheduled open, within 30 seconds; one already open finishes.

## The treasury {#treasury}

Payouts draw on each network's treasury, its seed's first address, and on nothing else. Fund it from **Receive**,
which shows its address and a QR code; the network's page shows it under Treasury. Sweeps then refill it.

An EVM treasury's history cannot be proven, so the ledger counts its balance only from a first **Count**: its funding
reads `needs_count`, and the network's page offers **Count…** beside an asset whose funding shows as not counted, or
**Start counting…** where nothing is uncounted. A Count asks you to type the amount back and give a reason, on every
deployment, and is audited; after it, top-ups count by themselves. Count each treasury asset once you have funded it,
and wherever a network's page offers either button.

## How fast the lanes go {#lane-pace}

Each lane runs on a fixed tick, whatever a `*_RPS` setting allows: a run sends at most one transaction, and a
settlement run settles at most one. On each api replica:

| Family | A lane sends at most | Its settlement settles at most |
|---|---|---|
| Tron, Solana, XRPL | One every 5 seconds, about 17,280 a day | One every 15 seconds, about 5,760 a day |
| EVM, every network together | One every 10 seconds, about 8,640 a day | One every 30 seconds, about 2,880 a day |
| Bitcoin payouts | One every 10 seconds, about 8,640 a day | One every 30 seconds, about 2,880 a day |

Payouts and sweeps are separate lanes, each with these ceilings, and either lane's settlement settles both kinds;
Bitcoin's sweeps are its consolidation runs ([BitcoinConsolidationStalled](../alerts/sweeps.md#bitcoinconsolidationstalled)).
Settlement is the lower ceiling: under a load past it, Tron, Solana and XRPL payouts still go out on time but reach
`payout.confirmed` later and later, and on EVM the address rule below slows the sends with it.

Every replica runs every lane, so the ceilings add up across replicas, but for one: EVM sends one transaction at a time
from each address, the next only once the last has its confirmations and has settled. On Ethereum, at its default 64
confirmations, about 13 minutes, the treasury sends about 100 transactions a day, payouts and its token sweeps' gas
top-ups together, however many replicas run.

## Payouts that may have reached the network {#signed-payouts}

A signed payout or sweep is recovered from the exact bytes kept when it was signed. It is signed again only where the
new bytes cannot be paid beside the old ones.

- **It lands.** When the scanner records its exact transaction, it settles as usual, even if its case already waits
  for an operator.
- **On EVM, the node lost it.** A payout the scanner has not seen after the retry delay is looked up on the node. If the
  node lost it, its nonce is still free and its fee still covers the network's base fee, the same bytes are sent again,
  unchanged. No attempt is spent and nothing changes state.
- **On EVM, the fee spiked.** Bytes whose fee is below the base fee are not sent again until the base fee falls back
  within their cap; the wait spends no attempt.
- **On EVM, its nonce was taken.** Another transaction took the payout's nonce, so its own bytes can never land. That is
  our key signing something Fiatless did not send: treat it as an incident. Once the chain has confirmed the taking, a
  person fails the payout from Cases, attesting that the other transaction is not this payout; the merchant gets
  `payout.failed` with `nonce_consumed_elsewhere` and its holds go back.
- **On EVM, the treasury's nonce runs ahead.** A treasury transaction Fiatless did not sign holds the network's payouts
  as `treasury_nonce_drift`, unsigned and spending no attempt, until it is mined or dropped
  ([TreasuryNonceDrift](../alerts/payouts.md#treasurynoncedrift)).
- **On Tron, Solana and XRPL, it expired.** Once its window has closed and the scanner has read every block that could
  hold it, the payout is signed again, or fails once its attempts are spent.
- **On Bitcoin, the node dropped it.** Nothing sends an accepted payout again: a person sends its bytes by hand
  ([PayoutNotOnChain](../alerts/payouts.md#payoutnotonchain)). Every version spends the same coins, so at most one
  confirms.

A case moves no money: the holds stay, settlement never waits on it, and it closes itself when the exact bytes land.
What each alert means and what to do is under [Payouts](../alerts/payouts.md) and [Sweeps](../alerts/sweeps.md).

## Rare cases {#rare-cases}

### Which USDT and USDC count as 1 USD {#one-usd-tokens}

The payout limits know them by contract, never by the coin's name:

| Network | Counted as 1 USD |
|---|---|
| Ethereum, BSC, Solana | USDT and USDC (on BSC, the Binance-Peg tokens) |
| Tron | USDT |
| Sepolia, Solana devnet | Circle's test USDC |
| Nile | The test USDT `TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf` |

Any other contract listed as USDT or USDC needs a fresh price, or its payouts wait. So do USDT and USDC on any other EVM
network. If one of them loses its peg, the limits still count it as 1 USD: choose **All manual** until it
is back.
