---
title: "Alerts"
---

# Alerts

Every rule in [alert-rules.yml](../../../../deploy/alert-rules.yml), linked to the section that says what to do.

## Readiness

| Alert | Severity | For | Summary |
|---|---|---|---|
| [FiatlessScrapeFailing](../alerts/readiness.md#fiatlessscrapefailing) | `page` | `5m` | The Fiatless scrape has stopped answering; every other alert here is now blind. |
| [FiatlessTargetDown](../alerts/readiness.md#fiatlesstargetdown) | `page` | `5m` | Prometheus cannot scrape the Fiatless replica `<instance>`. |
| [Watchdog](../alerts/readiness.md#watchdog) | `watchdog` |  | The alerting pipeline is alive; this alert always fires. |
| [ReplicaNotReady](../alerts/readiness.md#replicanotready) | `page` | `5m` | A replica has answered /readyz not ready for 5 minutes. |

## Scanners

| Alert | Severity | For | Summary |
|---|---|---|---|
| [ScannerStreamStalled](../alerts/scanners.md#scannerstreamstalled) | `page` | `10m` | The `<network>` scanner (stream `<stream>`) has not completed a step against its node in 15 minutes. |
| [ScannerBehindHead](../alerts/scanners.md#scannerbehindhead) | `page` | `10m` | The `<network>` scanner (stream `<stream>`) is more than 15 minutes behind the node's head. |
| [ScannerHeadFrozen](../alerts/scanners.md#scannerheadfrozen) | `page` | `10m` | The `<network>` scanner (stream `<stream>`) is at its node's head, but that block is over an hour old (three on Bitcoin). |
| [ScannerHalted](../alerts/scanners.md#scannerhalted) | `page` | `1m` | A scanner stream is halted and will not resume on its own. |
| [ChainBlocksPastTheirWindow](../alerts/scanners.md#chainblockspasttheirwindow) | `ticket` | `1h` | The `<network>` network holds more than ten times the blocks its window keeps. |

## Lanes

| Alert | Severity | For | Summary |
|---|---|---|---|
| [LaneHeartbeatMissing](../alerts/lanes.md#laneheartbeatmissing) | `page` | `5m` | Lane `<task>` has not recorded an outcome in 15 minutes. |
| [LaneFailingEveryCycle](../alerts/lanes.md#lanefailingeverycycle) | `page` | `5m` | Lane `<task>` has failed every cycle since its last success. |
| [LaneRunWedged](../alerts/lanes.md#lanerunwedged) | `page` | `5m` | Lane `<task>` has been inside one run for over 30 minutes. |
| [LaneNeverSucceeded](../alerts/lanes.md#laneneversucceeded) | `page` | `30m` | Lane `<task>` has never completed a successful cycle. |
| [LaneMakingNoProgress](../alerts/lanes.md#lanemakingnoprogress) | `ticket` | `10m` | The `<lane>` lane on network `<network>` has owed work for 2 hours and finished none. |

## History

| Alert | Severity | For | Summary |
|---|---|---|---|
| [WalletHistoryNeverCompletes](../alerts/history.md#wallethistorynevercompletes) | `ticket` | `6h` | Active deposit wallets have been stuck outside history status 'completed' for 6 hours. |
| [HistoryBackfillJobsDead](../alerts/history.md#historybackfilljobsdead) | `ticket` | `15m` | Wallet history backfill jobs have exhausted their attempts. |

## Recovery

| Alert | Severity | For | Summary |
|---|---|---|---|
| [RecoveryHoldOpen](../alerts/recovery.md#recoveryholdopen) | `page` | `5m` | A point-in-time recovery holds every payout, sweep and new deposit address until an operator accepts it. |
| [TreasuryBindingHalted](../alerts/recovery.md#treasurybindinghalted) | `page` | `5m` | The `<network>` treasury is halted: this seed derives another treasury than the bound one. |

## Payouts

| Alert | Severity | For | Summary |
|---|---|---|---|
| [WithdrawalsNotLeavingTheQueue](../alerts/payouts.md#withdrawalsnotleavingthequeue) | `page` | `30m` | Payouts have sat queued for 30 minutes; the payout lane is not claiming them. |
| [PayoutsOverTheFeeLimit](../alerts/payouts.md#payoutsoverthefeelimit) | `page` | `10m` | Payouts on network `<network>` wait unsigned: their network fee today is above what this deployment may sign. |
| [PayoutNotOnChain](../alerts/payouts.md#payoutnotonchain) | `page` | `5m` | A payout broadcast more than an hour ago is in no block on network `<network>`. |
| [OutboundReconciliationNeedsAnOperator](../alerts/payouts.md#outboundreconciliationneedsanoperator) | `page` | `5m` | Outbound reconciliation cases are parked for human resolution. |
| [OutboundReconciliationNotResolving](../alerts/payouts.md#outboundreconciliationnotresolving) | `ticket` | `1h` | Outbound reconciliation cases have stayed open for an hour; the node may not be answering. |
| [OutboundReorgCasesOpen](../alerts/payouts.md#outboundreorgcasesopen) | `page` | `15m` | A confirmed outbound transaction was orphaned by a chain reorganisation. |
| [TreasuryNonceDrift](../alerts/payouts.md#treasurynoncedrift) | `page` | `10m` | Treasury nonce `<value>` on network `<network>` (the node's pending count, or on the cursor path the confirmed block's account nonce) is not the gateway's; its payouts and gas top-ups wait. |
| [FailedPayoutLanded](../alerts/payouts.md#failedpayoutlanded) | `page` | `1m` | The treasury paid a payout the gateway had failed; the ledger still holds that money. |
| [TreasuryOutflowNotByTheGateway](../alerts/payouts.md#treasuryoutflownotbythegateway) | `page` | `1m` | Money left a treasury in a transaction the gateway did not make (`<kind>`). |
| [TreasuryIncidentsUnacknowledged](../alerts/payouts.md#treasuryincidentsunacknowledged) | `ticket` | `30m` | A treasury incident (`<kind>`) waits for an operator to acknowledge it. |
| [LaneItemSetAside](../alerts/payouts.md#laneitemsetaside) | `page` | `5m` | A `<lane>` item failed the same way five times in a row and waits for an operator. |
| [PayoutsNearTheDailyLimit](../alerts/payouts.md#payoutsnearthedailylimit) | `ticket` |  | The last 24 hours' payouts without approval passed 85% of the install's daily USD limit. |
| [ManyPayoutsWithoutApproval](../alerts/payouts.md#manypayoutswithoutapproval) | `ticket` |  | More than 40 payouts left without approval in the last hour. |
| [ManyPayoutDestinationsToday](../alerts/payouts.md#manypayoutdestinationstoday) | `ticket` |  | Payouts went to more than 200 destination addresses today (UTC). |
| [ApprovedPayoutsFarOverTheDailyLimit](../alerts/payouts.md#approvedpayoutsfaroverthedailylimit) | `page` |  | Operators approved more than ten times the install's daily USD payout limit today (UTC). |
| [OnePersonApprovesManyPayouts](../alerts/payouts.md#onepersonapprovesmanypayouts) | `page` |  | One console user approved 5 or more payouts in 10 minutes. |
| [PayoutWaitsForApproval](../alerts/payouts.md#payoutwaitsforapproval) | `ticket` |  | A payout has waited more than an hour for an operator's approval. |
| [SecurityControlChanged](../alerts/payouts.md#securitycontrolchanged) | `page` |  | A money control changed in the last hour (`<action>`). |

## Sweeps

| Alert | Severity | For | Summary |
|---|---|---|---|
| [DepositsNotSwept](../alerts/sweeps.md#depositsnotswept) | `ticket` | `15m` | A deposit on network `<network>` has waited 6 hours for a sweep. |
| [SweepsWaitingForNativeFunds](../alerts/sweeps.md#sweepswaitingfornativefunds) | `page` | `15m` | The ledger is short of native on network `<network>`: `<value>` sweeps wait for their fee holds. |
| [SweepNotOnChain](../alerts/sweeps.md#sweepnotonchain) | `ticket` | `5m` | A `<kind>` broadcast more than an hour ago is in no block on network `<network>`. |
| [DepositKeyDerivesAnotherAddress](../alerts/sweeps.md#depositkeyderivesanotheraddress) | `page` | `1m` | A customer address on network `<network>` has a key that derives another address; nothing sweeps it. |
| [BitcoinConsolidationStalled](../alerts/sweeps.md#bitcoinconsolidationstalled) | `ticket` | `2h` | Bitcoin consolidation runs have not been broadcast in 2 hours. |
| [BitcoinConsolidationNotConfirming](../alerts/sweeps.md#bitcoinconsolidationnotconfirming) | `ticket` | `12h` | A Bitcoin consolidation has been in flight for 12 hours without confirming. |

## Deposits

| Alert | Severity | For | Summary |
|---|---|---|---|
| [LedgerAboveChain](../alerts/deposits.md#ledgerabovechain) | `page` | `5m` | The ledger counts more at a customer address than the chain holds. |
| [DepositGapsOpen](../alerts/deposits.md#depositgapsopen) | `ticket` | `30m` | A customer address holds money no decoded deposit accounts for. |
| [DepositReconciliationReadsFailing](../alerts/deposits.md#depositreconciliationreadsfailing) | `ticket` | `2h` | Customer addresses have not been read on chain for two hours; a gap there goes unseen. |
| [DepositBalanceChecksBehind](../alerts/deposits.md#depositbalancechecksbehind) | `ticket` | `30m` | A balance check on network `<network>` has waited 6 hours past its time; a gap there shows late. |
| [UnrequestedArrivalsOpen](../alerts/deposits.md#unrequestedarrivalsopen) | `ticket` | `30m` | A customer address on network `<network>` received an asset it did not request. |

## Ledger totals

| Alert | Severity | For | Summary |
|---|---|---|---|
| [KeptTotalDrifted](../alerts/ledger.md#kepttotaldrifted) | `page` | `5m` | The kept `<kept>` of network `<network>` differs from the history it sums. |
| [WalletActivityDrifted](../alerts/ledger.md#walletactivitydrifted) | `ticket` | `30m` | The Wallets list's last activity on network `<network>` differs from the wallets' movements. |
| [KeptTotalsUnchecked](../alerts/ledger.md#kepttotalsunchecked) | `ticket` | `30m` | No pass has compared every kept total with its history for over an hour. |

## Webhooks

| Alert | Severity | For | Summary |
|---|---|---|---|
| [OutboxNotDraining](../alerts/webhooks.md#outboxnotdraining) | `page` | `10m` | The oldest unpublished event is over 15 minutes old; integrators are not being called. |
| [WebhookDeliveriesNotDraining](../alerts/webhooks.md#webhookdeliveriesnotdraining) | `page` | `10m` | A webhook delivery has been due for over 15 minutes; integrators hear of payments and payouts late. |
| [WebhookDeliveriesFailing](../alerts/webhooks.md#webhookdeliveriesfailing) | `ticket` | `5m` | Webhook deliveries exhausted their attempts in the last hour. |
