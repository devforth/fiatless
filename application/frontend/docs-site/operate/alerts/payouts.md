---
title: "Payouts"
---

# Payouts

Alerts about payouts: what each one means, and what to do.

## WithdrawalsNotLeavingTheQueue {#withdrawalsnotleavingthequeue}

## PayoutsOverTheFeeLimit {#payoutsoverthefeelimit}

## PayoutNotOnChain {#payoutnotonchain}

## OutboundReconciliationNeedsAnOperator {#outboundreconciliationneedsanoperator}

## OutboundReconciliationNotResolving {#outboundreconciliationnotresolving}

## OutboundReorgCasesOpen {#outboundreorgcasesopen}

## TreasuryNonceDrift {#treasurynoncedrift}

## FailedPayoutLanded {#failedpayoutlanded}

## TreasuryOutflowNotByTheGateway {#treasuryoutflownotbythegateway}

## TreasuryIncidentsUnacknowledged {#treasuryincidentsunacknowledged}

## LaneItemSetAside {#laneitemsetaside}

## PayoutsNearTheDailyLimit {#payoutsnearthedailylimit}

Today's payouts that went out without approval passed 85% of the daily USD limit. Under Auto within limits the payout
that would pass it waits for approval. Expected volume: raise the limit on Payout approval. Unexpected volume: switch
to All manual there and rotate the API key the payouts came from.

## ManyPayoutsWithoutApproval {#manypayoutswithoutapproval}

More than 40 payouts went out without approval in the last hour; the shipped limit holds the 61st.

## ManyPayoutDestinationsToday {#manypayoutdestinationstoday}

Payouts went to more than 200 different addresses today (UTC). A stolen key that splits its payouts below the
per-address limit shows this way.

## ApprovedPayoutsFarOverTheDailyLimit {#approvedpayoutsfaroverthedailylimit}

People approved more than ten times the daily limit today (UTC). Check who approved them in the audit log
(`withdrawal.approved`).

## OnePersonApprovesManyPayouts {#onepersonapprovesmanypayouts}

One console user approved 5 or more payouts in 10 minutes. Confirm the batch with the person; if they did not approve
it, sign the account out and reset its second factor on Users.

## PayoutWaitsForApproval {#payoutwaitsforapproval}

A payout has waited more than an hour for an operator's approval, and the merchant's customer is still waiting. Open
Payouts on To approve (Home's Needs attention links to it), read why each one waits, and approve or reject it there.
