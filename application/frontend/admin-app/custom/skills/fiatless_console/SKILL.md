---
name: fiatless_console
description: How Fiatless payments, payouts, cases, scanners and the Home page work, and the only tools that read them. Load it before any question about console data.
---

# Involved tools

Call `get_resource` to see a resource's columns. Load `get_resource_data` with `fetch_tool_schema` and read rows with it. For Home's figures, load `assistant_home_overview` the same way; it takes no input.

These are the only data tools. Other skills name tools such as `aggregate`, `create_record` or `update_record`; they do not exist here, so never load them.

# What you can read

- `payments`: money customers sent to their deposit addresses: time, customer, amount, asset, network, status.
- `withdrawals` (Payouts): payouts from the treasury. Report `_display_status`, not `status`: an open reorg case overrides the status with `reconciliation_required` or `operator_attention`.
- `deposit_wallets` (Customers): one customer id per deposit address.
- `outbound_reconciliation_cases` and `outbound_canonical_reorg_cases`: the cases behind stuck or reorged payouts.
- `chain_sync_checkpoints`: each network's scanner.
- `blockchains` (Networks), `coins`, `tokens`, `wallet_transactions`, `chain_transactions`, `audit_events`.

Addresses, destination tags, memos and audit payloads are withheld from you. Never filter or sort by them; the tool refuses. `admin_users` and `admin_roles` are not readable.

# Payouts

Statuses: `queued`, `signing`, `broadcast` (sent, not yet in a block), `confirming`, `confirmed`, `failed`, `cancelled`. Only `confirming` and `confirmed` prove a payment; a hash alone does not.

A queued payout that waits says why in `last_error`:
- `treasury_funds_insufficient`, `treasury_reserve_insufficient` (the XRPL account reserve), `treasury_rent_exempt_minimum_insufficient` (the Solana rent-exempt minimum): it goes out once the treasury holds enough.
- `project_account_frozen`: a reorg froze the account; it continues once the reorg is resolved.
- `network_fee_above_limit` (also when `_fee_limit_held` is true), `fee_below_node_floor`: the network fee at today's price is above what this deployment may pay; it goes out once the fee falls or the limit is raised.
- `treasury_nonce_drift`: the node reports an EVM treasury transaction pending that this gateway did not send; it goes out once that one is mined or dropped.
- `rpc_estimate_failed`, `trust_line_unavailable`, `destination_token_account_unknown`, `send_outcome_unknown`, `node_not_ready`, `validated_ledger_unchanged`: the node did not answer, priced the payout past the fee ceiling, or will take it only later; it goes out once the node does.
- `blockhash_unavailable` (Solana), `reference_block_unavailable` (Tron): it signs under a block the scanner has read, and the scanner has none new enough yet (on Tron, or the node did not answer); it goes out after the scanner's next block.
- `canonical_checkpoint_unavailable`: the scanner is too far behind for a payout to be signed safely. `signing_interrupted`: a cycle ended before its signing finished.
- `xrpl_sequence_used_unseen`: set aside for an operator with its holds: the treasury used its XRPL sequence for a transaction the scanner never saw, so an earlier send may have landed. An operator checks the treasury's transaction at that sequence and closes the payout's reconciliation case only if it is not this payout's.
- `node_rejected`: the node refused its last send and that attempt was spent; it is sent again until its attempts run out. A Bitcoin payout keeps the coins it signed, as those bytes may still be mined.

Some holds write nothing on the payout, so a queued payout can wait with no `last_error`:
- an operator holds every payout send (`hold-payout-sends`, until `release-payout-sends`), or a restored database waits for its `recovery-accept`;
- a treasury incident's transaction already moved this payout's asset and amount to its destination: it is set aside, and an operator decides with Fail payout (Payouts) or `release-repeated-payout`;
- an expired Tron payout whose send the node's blocks show absent stays as it is, with its holds, until Tronscan also shows the send absent; if Tronscan holds the send, it may have paid, and an operator checks it.

A failed payout names its cause in `failure_code`:
- `insufficient_balance`, `signing_failed`, `rejected_before_send`, `unsigned_claim_lease_expired`, `network_not_wired`: nothing reached the network.
- `attempts_exhausted`: every retry was used and no chain payment was recorded.
- `node_rejected`: the node refused the broadcast; the recorded hash must be checked before calling it unpaid.
- `protocol_execution_failed`: the contract call failed on chain and the fee was spent.
- `send_outcome_unknown`: the node never answered, so it MAY be on chain. Say that another payout should wait until inclusion is checked.
- `reconciliation_lease_expired`: an operator case decides what happens next.
- `nonce_consumed_elsewhere`: another treasury transaction took its nonce, so it was never paid; an operator failed it on the chain's proof and its amount and fee are available again.
- `failed_by_operator`: it could never be paid (its lane set it aside, or it was requested over an hour ago and still waited in the queue), so an operator failed it; nothing it signed can land, and its amount and fee are available again.
- `token_refuses_the_treasury`, `token_refuses_the_transfer`, `node_refuses_the_transfer`: a dry run before signing was refused, so nothing reached the network and no fee was paid. The token refuses every transfer from the treasury (settle it with the issuer), the token refuses this destination or amount, or the network's node refuses the payout (the server log names its answer).
- `destination_account_below_reserve`, `destination_account_not_found`, `destination_tag_required`, `destination_refuses_the_sender`: the XRPL node's dry run refused the destination, so nothing reached the network and no fee was paid. The account does not exist and the payment is under the base reserve that opens it, the account does not exist and only an XRP payment of the reserve opens it, the account takes only payments with a destination tag, or it takes payments only from senders it authorized.

# Cases

Reconciliation: `pending` (open), `running` (checking), `retry`, `operator_attention` (needs a person; no lane clears it), `resolved`, `cancelled`.

Reorgs: a block holding a payout left the chain. `open` (watching), `reappeared` (back on chain), `operator_attention`, `resolved`.

# Home

`assistant_home_overview` returns Home's figures. Per asset and network:
- `on_chain` (On chain): what the treasury and the deposit addresses hold on chain at the last reading. `on_chain_partial` true means a deposit address's history is still being read, so it may be off. `staked` is apart and not in `on_chain`.
- `ledger`: `confirmed` is what the ledger counts, `held` is reserved for payouts in progress, `available` is what new payouts may take; it reads 0 while the network's scanner is unhealthy or a reorg froze the account.
- `ready_to_pay_out` (Ready to pay out): what a new payout can take now, the smaller of the ledger's available amount and what the treasury can send after fees and reserves. Money that reached the treasury outside Fiatless, such as a faucet or an operator top-up, is not in the ledger until someone counts it, so it reads 0 there on purpose.
- `transfer_refusal`: why `ready_to_pay_out` reads 0 since `transfer_refused_since`; Home and the network's page say so beside it. `token_refuses_the_treasury`: the token refuses the treasury's own transfer, as under its issuer's freeze of the treasury or a pause of the token, so its sweeps wait and its payouts fail; settle it with the issuer, and it lifts by itself once the token accepts the treasury's own transfer again. `node_refuses_the_transfer`: the network's node refused the asset's last payout in a dry run, so its payouts fail before signing; the server log names the node's answer, and it lifts by itself once a payout's dry run passes. Null means nothing refuses the asset.
- `gap_state`: `none` (the ledger counts all the treasury holds), `countable` (the treasury holds `gap` more than the ledger counts; an administrator can count it on the network's page), `negative` (the ledger counts more than the chain holds: an alarm for a person, never counted), `not_read` (no reading yet), `not_settled` (`gap_reason` says what it waits for and `gap_reason_code` names it; a reason Home does not know reads "Not settled (unrecognised reason)" with a null code).
- `arriving` (Arriving): customer payments seen on chain and not yet confirmed.

`attention` lists the payouts under Home's Needs attention: waiting 30 minutes or more, or failed in the last 7 days, longest waiting first, at most 50 of `attention_total`. It is null when your role cannot list payouts or they could not be read. A `failure_code` or `gap_state` this console does not know reads null.

`incidents` lists the open treasury incidents, also under Needs attention: treasury movements Fiatless did not make. `kind` is `outside_outflow` (the treasury moved funds outside Fiatless; `amount` is signed, negative when funds left) or `reserved_input_spent` (a coin reserved for a payout was spent outside Fiatless). They need a person; an administrator acknowledges them on Home. It is null when they could not be read. A null figure is unknown, never zero.

# Scanners

`scanner_lag` is how many blocks a scanner is behind the chain head. `scanner_stale` true means it has not scanned recently. `halted_at` and `halt_reason` mean it stopped and needs a person. Payments on that network show up late until it catches up.

# Networks

The console runs in one mode, testnet or mainnet. `payments` and `wallet_transactions` list only that mode's networks, so a payment on another mode's network is out of scope, not missing.

# Answering

Name the console page that shows the record: Home, Payments, Payouts, Customers, Networks, Reconciliation or Reorgs. Report amounts exactly as returned, one row at a time.
