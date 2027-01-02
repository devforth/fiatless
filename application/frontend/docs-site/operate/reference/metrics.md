---
title: "Metrics"
---

# Metrics

Every metric the api exports at `GET /api/v1/admin/metrics`, with its type, its labels and its help text. [Monitoring](../connect/monitoring.md) says how Prometheus scrapes it, and [Alerts](alerts.md) lists the rules that read these metrics. A test writes this page from the code.

| Metric | Type | Labels | Help |
|---|---|---|---|
| `fiatless_bitcoin_sweep_runs` | gauge | `status` | Bitcoin consolidation runs by status; withdrawals spend the treasury, so a stalled run blocks payouts. |
| `fiatless_build_info` | gauge | `commit`, `version` | Always 1; its labels name the release and the commit this replica runs. |
| `fiatless_chain_blocks` | gauge | `network`, `network_id` | Blocks the network holds: its window, the blocks from its safe and finalized tags up, and the older ones a stored row names. |
| `fiatless_chain_blocks_referenced` | gauge | `network`, `network_id` | Blocks below the network's window kept because a stored row names them, as the prune last counted them. |
| `fiatless_chain_blocks_window` | gauge | `network`, `network_id` | The newest blocks the network keeps whatever names them: twice its deepest rewind plus its confirmations, at least 256. |
| `fiatless_chain_sync_block_age_seconds` | gauge | `network`, `network_id`, `stream` | Age of the newest block a scanner stream has scanned, by the block's own time, at the head too. |
| `fiatless_chain_sync_checkpoint_age_seconds` | gauge | `network`, `network_id`, `stream` | Seconds since a scanner stream last completed a step against its node; a step at the head with no new block counts. |
| `fiatless_chain_sync_checkpoint_position` | gauge | `network`, `network_id`, `stream` | Next block position each scanner stream will read. |
| `fiatless_chain_sync_checkpoints_halted` | gauge |  | Scanner streams frozen by a halt; each one needs https://fiatless.devforth.io/operate/incidents/halted-scanner. |
| `fiatless_chain_sync_lag_blocks` | gauge | `network`, `network_id`, `stream` | Blocks between the node's head, as the scanner last observed it, and the last block it scanned. |
| `fiatless_chain_sync_lag_seconds` | gauge | `network`, `network_id`, `stream` | While a stream is behind the node's head, the age of the newest block it has scanned; 0 at the head. |
| `fiatless_deposit_balance_check_oldest_due_seconds` | gauge | `network`, `network_id` | Seconds the balance check due longest on the network has waited: a customer address's asset is due once its history is walked and the asset accepted, a minute after its first reading, 15 minutes after a movement there or a failed read, and a day after any other; 0 when none is due. |
| `fiatless_deposit_balance_read_failures` | gauge | `network_id` | Active deposit wallets whose last on-chain balance read failed, by network; none of them is compared. |
| `fiatless_deposit_gap_incidents_open` | gauge | `kind` | Open deposit reconciliation incidents by kind: deposit_gap is money on chain at a customer address no decoded deposit accounts for; ledger_above_chain is the ledger counting money the chain does not hold. |
| `fiatless_deposit_keys_set_aside` | gauge | `network_id` | Customer addresses' assets set aside at once because the address's key derives another address, by network: nothing signs their sweeps until the seed that issued them is back and an operator returns them. |
| `fiatless_deposit_unswept_seconds` | gauge | `asset_id`, `auto_sweep`, `network`, `network_id` | Seconds since the oldest confirmed deposit of a swept asset that no sweep has confirmed since, nor the planner found empty or below its minimum, or on Bitcoin a deposit coin no consolidation took; only deposits from the last 7 days are read. auto_sweep is off while a person has the network's Auto sweep off. |
| `fiatless_evm_treasury_nonce_drift` | gauge | `network`, `network_id` | The treasury nonce the gateway did not allocate, by network: the node's pending count, or on the cursor path (a count at or below the gateway's next nonce) the account nonce the confirmed block shows above that next nonce; while present, the network's payouts wait unclaimed and its sweeps' gas top-ups are not signed. |
| `fiatless_held_payment_oldest_seconds` | gauge | `network_id` | Seconds the held payment open longest on a network has waited: for the shop's answer, for an operator's approval, or on its way to an address. A payment that is not confirmed any more is left out. |
| `fiatless_history_backfill_attempts_exhausted` | gauge | `network_id` | Customer addresses and treasuries whose history failed after its job spent every attempt, by network; Retry in the console enrolls one again. |
| `fiatless_history_backfill_jobs` | gauge | `status` | Wallet history backfill jobs by status. |
| `fiatless_kept_totals_checked_seconds` | gauge |  | Seconds since a pass last compared every kept total of every network with its history; -1 before the first pass finishes. |
| `fiatless_kept_totals_drifted` | gauge | `kept`, `network`, `network_id` | Rows of a kept total that differ from the history they sum, by kept total and network; any is a write past the schema's triggers, and the payout gates and Home read the wrong figure. |
| `fiatless_lane_items_quarantined` | gauge | `lane` | Lane items set aside for an operator after failing the same way five times in a row, by lane. |
| `fiatless_lane_stalled_seconds` | gauge | `lane`, `network`, `network_id` | Seconds a lane has owed work on a network without finishing any; absent while it owes nothing. |
| `fiatless_outbound_reconciliation_cases` | gauge | `status` | Outbound reconciliation cases by status; anything not resolved is operator work. |
| `fiatless_outbox_events_unpublished` | gauge |  | Durable events not yet fanned out to webhook deliveries. |
| `fiatless_outbox_oldest_unpublished_seconds` | gauge |  | Age of the oldest unpublished event; 0 when the outbox is drained. |
| `fiatless_payout_approval_oldest_wait_seconds` | gauge |  | How long the oldest payout waiting for approval has waited since it was requested; 0 when none waits. |
| `fiatless_payout_approvals_by_one_person_10m` | gauge |  | The most payouts one console user approved in the last 10 minutes, held payments they sent to an address among them. |
| `fiatless_payout_daily_limit_usd` | gauge |  | The install's daily payout limit in USD: what 24 hours' payouts may total without approval under Auto. |
| `fiatless_payouts_approved_usd_today` | gauge |  | USD of the payouts operators approved since 00:00 UTC, and of the held payments they sent to an address, at the rates they were created or sent with. |
| `fiatless_payouts_awaiting_approval` | gauge |  | Payouts, and held payments to be sent to an address, waiting for an operator's approval. |
| `fiatless_payouts_off_chain` | gauge | `network_id` | Ended payouts, sweeps and gas top-ups that a chain reorganisation left without the transaction that ended them, their own or another, by network: confirmed payouts, and held payments sent to an address, that have no transaction of their own on chain, or only ones that did not pay them, and any other that may still land. On Bitcoin only payouts are counted. |
| `fiatless_payouts_without_approval_usd_24h` | gauge |  | USD of the payouts created in the last 24 hours that the approval never held, held payments sent to an address among them, at the rates they were created with, USDT and USDC at 1 USD; another coin's payout with no fresh rate counts nothing. |
| `fiatless_ready` | gauge |  | 1 while GET /readyz answers ready; 0 while it answers starting or degraded. |
| `fiatless_recovery_hold_open` | gauge |  | 1 while a point-in-time recovery holds every payout, sweep and new deposit address until an operator accepts it (fiatless recovery-status); nothing clears it by itself. |
| `fiatless_security_changes_last_hour` | gauge | `action` | Audit events of this action in the last hour: a change to the payout approval or its limits, a price source, a webhook endpoint, an account or role, an AI client's access, or a confirmation or fee policy. |
| `fiatless_sweeps_waiting_for_native_funds` | gauge | `network`, `network_id` | Queued sweeps whose fee ceiling the ledger's native balance on the network cannot hold; they wait unclaimed, spending no attempt, until the treasury is funded and counted. |
| `fiatless_task_consecutive_failures` | gauge | `task` | Failed cycles since the lane last completed two clean cycles in a row; a lane failing every cycle still heart-beats. |
| `fiatless_task_heartbeat_age_seconds` | gauge | `task` | Seconds since a scheduled task last recorded any outcome. |
| `fiatless_task_last_success_age_seconds` | gauge | `task` | Seconds since a scheduled task last completed successfully; -1 when it never has. |
| `fiatless_task_running_seconds` | gauge | `task` | Seconds the current run has been in flight; 0 when the task is idle. |
| `fiatless_treasury_binding_halted` | gauge | `network`, `network_id` | 1 for each network whose seed derives another treasury than the bound one: it issues no address and pays and sweeps nothing until the seed returns or a re-bind and a restart. |
| `fiatless_treasury_incidents_unacknowledged` | gauge | `kind` | Treasury incidents no operator has acknowledged, by kind; failed_payout_landed is a payout that failed, or was confirmed on another transaction, and that the treasury paid after all. |
| `fiatless_up` | gauge |  | Always 1 when the API can read its own operational state. |
| `fiatless_wallet_history_sync` | gauge | `status` | Active deposit wallets by history sync status; only 'completed' is ever consolidated, and 'used_before' never is: an operator's case, not a stall. |
| `fiatless_webhook_deliveries` | gauge | `status` | Webhook deliveries by status: pending and delivering as they stand; failed and superseded count every delivery that ever ended so, and removing old deliveries never lowers them. Delivered ones are not counted. |
| `fiatless_webhook_oldest_due_delivery_seconds` | gauge |  | How long the oldest delivery due to an active endpoint has waited past its attempt time; 0 when none is due. |
| `fiatless_withdrawal_unlanded_seconds` | gauge | `kind`, `network`, `network_id` | Seconds since the oldest broadcast or confirming withdrawal of its kind whose transaction is not on chain was broadcast. |
| `fiatless_withdrawals` | gauge | `kind`, `status` | Withdrawals by durable status and kind (payout, sweep or gas_top_up). |
| `fiatless_withdrawals_over_the_fee_limit` | gauge | `kind`, `network_id` | Withdrawals whose network fee at today's price is above what their lane may sign, by network and kind; they wait unsigned, spending no attempt, until the price falls or the limit is raised. |
