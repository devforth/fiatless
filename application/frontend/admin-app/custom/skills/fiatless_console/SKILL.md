---
name: fiatless_console
description: The map of the Fiatless console, page by page with who may act on each, and how payments, payouts, cases, scanners and the Home page work, with the only tools that read them. Load it before any question about the console or its data.
---

# Involved tools

Call `get_resource` to see a resource's columns. Load `get_resource_data` with `fetch_tool_schema` and read rows with it. For Home's figures, load `assistant_home_overview` the same way; it takes no input.

These are the only data tools. Other skills name tools such as `aggregate`, `create_record` or `update_record`; they do not exist here, so never load them.

# What you can read

- `payments`: money customers sent to their deposit addresses: time, customer, amount, asset, network, status.
- `withdrawals` (Payouts): payouts from the treasury. Report `status`.
- `deposit_wallets` (Customers): one customer id per deposit address.
- `outbound_reconciliation_cases` and `deposit_gaps`: the cases behind stuck payouts, and customer addresses whose balance on chain differs from what the ledger counts.
- `chain_sync_checkpoints`: each network's scanner.
- `blockchains` (Networks), `coins` (Assets), `confirmation_policy_heads`, `wallet_transactions` (Transactions), `chain_transactions`, `audit_events` (Audit log).

Addresses, destination tags, memos and audit payloads are withheld from you. Never filter or sort by them; the tool refuses. `admin_users` and `admin_roles` are not readable.

# Pages

Every page is under /admin. Give a page as a markdown link to its path, for example [Receive](/admin/receive). A record opens at its list's path plus /show/ and its id, for example /admin/resource/withdrawals/show/ followed by the payout's id; use the id as the link text. A link carries no query, with one exception: Receive takes the coin and the network, /admin/receive?coin=COIN_ID&network=NETWORK_ID, where COIN_ID is the `id` of a `coins` row and NETWORK_ID the `id` of a `blockchains` row; network=NETWORK_ID alone chooses that network and its own coin. A page shows only what the viewer's role may read, and a button only to a role that may press it (see Who may act).

## Home (/admin/overview)
What is in custody (a mark beside the total names any coin with no price, which the total leaves out, and any priced from one source, which it counts), the treasury over 7 or 30 days (each day at its closing price; a day opens its movements on Transactions), what needs attention (payouts to approve, with how long the oldest has waited, payouts waiting or failed, money spent outside Fiatless, items a lane set aside), each network's holdings, and the latest payments and payouts, with the treasury's own top-ups and other movements while Include treasury is ticked; each row opens its page. Read its figures with `assistant_home_overview`. Buttons: Receive and Top up, Acknowledge on money spent outside Fiatless, Return to lane on a set-aside item (and It was not paid for a sweep or a gas top-up).

## Receive (/admin/receive)
The treasury's address for one coin on one network, to top the treasury up: choose the coin first, then the network among those that carry it (a coin on one network needs no choice). Each address shown is audited. Every page then says when a deposit to the treasury is seen in a block and when it is credited, or that it needs a Count.

## Payments (/admin/resource/payments)
Money customers sent to their deposit addresses, newest first: search by customer, filter by status (Pending, Confirming, Confirmed), network, asset and time. A confirming row shows its count, such as "Confirming 2/6". A payment opens a panel with its transaction and confirmations. Nothing to press.

## Held payments (/admin/held-payments)
With HOLD_PAYMENTS on, confirmed payments wait at the customer's address for the merchant's answer: newest first, with each one's status (Waiting, To approve, Sending, Returned, Released) and why it waits again. An operator can answer for the merchant: Release lets the next sweep take what is still at the customer's address to the treasury, Send… sends it to an address, and Approve… sends one the merchant named an address for past the payout limits. None can be taken back.

## Payouts (/admin/resource/withdrawals)
Payouts from the treasury: search by reference, filter by status (To approve, Queued, Signing, Sent, Confirming, Confirmed, Failed), network, asset and time created. New payout opens /admin/resource/withdrawals/create, and shows only when the console's own API key holds payouts:write; without it, Payouts and New payout say that this console cannot create payouts, and link the docs on the console's key: payouts then come from the merchant's backend. The Hold sends switch holds every send, payouts, sweeps and gas top-ups, for a backup or a drill: payouts still queue, each queued one says Sends are on hold, and nothing leaves until it is switched back. A payout's page says why it waits or failed, offers Approve and Reject for one that waits for approval, Top up when the treasury is short, two ends for a stuck one in Details (This transaction paid it, which asks for the hash, and It was not paid), and Send anyway beside the outside transfer that seemed to pay it (named with its case), once checked on chain that the transfer paid something else.

## Customers (/admin/resource/deposit_wallets)
One row per customer id and deposit address, with its network and status: Ready, Syncing, or Failed with its reason. A customer's page shows the address, each coin its network takes and any other it holds, with the amounts, and the newest payments. Nothing to press.

## Networks (/admin/resource/blockchains)
This deployment's networks, each scanner's state and the confirmations each needs. Add token lists a token where the page offers it. Networks come from the install's settings, a new EVM network too: nothing in the console adds one. A network's page, /admin/resource/blockchains/show/ followed by the network's id, shows what is in custody there, its treasury and its payments in and payouts out per day (a day opens them on Transactions, Payments or Payouts), Receive, Sweep now with the last sweep, the Auto sweep switch, and Count… (or Start counting…) for money that reached the treasury outside Fiatless. A halted scanner shows under Needs attention with Clear halt, which lets it read the block it stopped at again. Its Details list the assets (on chain, a token's Deposits and Payouts switches, sweep minimum), one status row (scanner, last block, confirmations with Change, an EVM network's fee limits with Change (with none set it only receives), sweeping, last sweep, open cases), Recent sweeps (each sweep and gas top-up: Sweeping, Waiting for gas, Waiting with why, Done, Failed, or Cancelled when nothing left the address), and under Technical the sync, who set the confirmations and why, and the identifiers, the treasury among them. A network whose treasury had activity on chain before Fiatless bound it says Used before Fiatless: if anyone else ever held its seed, a permit or permission they signed can still move its money; nothing is refused, and the remedy is moving its money to a treasury nobody else has held.

## Transactions (/admin/resource/wallet_transactions)
Every movement on this deployment's addresses, the treasury's included: search by hash or id, filter by status (Reverted included), network, asset and time. A row opens its transaction's page. Nothing to press.

## Assets (/admin/resource/coins)
Each coin, the networks that carry it, whether its deposits, payouts and sweeps are on, and its price. Add token lists a token where the page offers it; More holds New asset. A coin's page, /admin/resource/coins/show/ followed by the coin's id and opened from an asset row on a network's page, lists its price sources (the market each rate provider is asked for its price) with Edit price sources; the next price poll asks the new ones, and nothing else on the coin changes.

## Cases (/admin/cases)
Everything waiting for a person, in three tabs. Outgoing: reconciliation cases of whatever leaves an address of ours, with Open payout for one that waits for a person: the payout is ended on its own page, and its case closes with it; a sweep's or a gas top-up's case waits here too, tagged Sweep or Gas top-up, with It was not paid beside it. Treasury: shortfalls with Top up, and money spent outside Fiatless with Acknowledge, which asks Was this a payout?: No sends the payouts that transfer paid exactly, Yes or Not sure keeps them waiting. Deposit gaps: Credit, and Take back credit where the ledger counts more than the chain and the address has a credit. A case with no button says what to do and links its runbook.

## Audit log (/admin/resource/audit_events)
Who did what and when: every console change, door and assistant question, by people and by the automation. Filter by who, action group and time; Export saves it.

## Prices (/admin/rates)
Each coin's USD price and the sources counting towards it. A source can be switched off, with a reason, and on again; one the collector switched off as an outlier returns by itself after 30 minutes near its peers.

## Webhooks (/admin/webhooks)
The endpoints Fiatless sends signed events to, how many of the allowed 50 are active, and the events each takes: every type, or the ones ticked by group (Payments, Payouts, Addresses). Add endpoint shows the new endpoint's signing secret once. A row opens Rotate secret (a new secret, shown once; the old one stops at once), Disable (for good: its URL registers anew) and its events with Save. An http endpoint is marked Not encrypted: its event bodies cross in clear text. Private addresses: Block private addresses is on by default; off, webhooks may also reach exactly the listed addresses and ranges, and a cloud metadata address only when listed by itself. The Deliveries tab (/admin/webhooks?tab=deliveries) lists each event sent to each endpoint, newest first, with its status (Delivered, Retrying, Failed, or Skipped for a detection its outcome overtook), attempts and last code; Send again sends a failed or delivered one again as a new delivery of the same event.

## Payout approval (/admin/payout-approval)
Whether payouts wait for a person: Auto within limits (the shipped mode: a payout over a limit waits, and so does one of a coin with no fresh USD price, whose price sources changed in the last 24 hours, or whose price is more than 25% below its recent payouts; USDT and USDC count as 1 USD and need no price), All manual, or Off; and the limits in USD an hour, in 24 hours and to one address in 24 hours, in payouts an hour and in 24 hours, and in USD to new addresses in 24 hours (1,000 shipped: its reason starts "new address"), with the days after a confirmed payout until an address is known (3 shipped; approving a payout to an address makes it known at once). Save changes takes a reason and applies to the next payout; a payout already waiting keeps waiting. Home says when the shipped limits stand, or when every payout but USDT and USDC waits because USD prices are off.

## Users (/admin/resource/admin_users)
Console accounts and their roles: Invite, Edit, Delete, End sessions and Reset 2FA. Nobody acts on an account that outranks them.

## Roles (/admin/resource/admin_roles)
Which permissions each role holds, as a matrix to change and save; New role, Edit, Duplicate and Delete.

# Who may act

Each button needs one permission. The seeded roles hold them as below; security_admin holds every one, and an administrator may grant any of them to another role. You take no action yourself: name the page, the button and the permission.

- `custom:reference.read`: the networks, coins and prices every screen reads; every role.
- `custom:balances.read`: balances, what can be paid out and what is arriving; observer, merchant and operator.
- `custom:withdrawals.create`: New payout; merchant and operator.
- `custom:treasury.receive`: Receive and Top up; merchant and operator.
- `custom:blockchains.configure`: Add token on Networks and Assets, and a token's Deposits and Payouts switches on a network's page; operator.
- `custom:fee_policy.configure`: Change an EVM network's fee limits on its page; operator.
- `custom:rate_sources.configure`: switch a source on Prices; operator.
- `custom:coins.price_sources`: Edit price sources on a coin's page; operator.
- `custom:sweeps.run`: Sweep now and Auto sweep on a network's page; operator.
- `custom:sweeps.interval`: Interval on a network's Auto sweep, how long it waits between passes; operator.
- `custom:treasury_incidents.acknowledge`: Acknowledge money spent outside Fiatless; operator.
- `custom:lane_items.return`: Return to lane on Home, and Retry beside a failed history on a network's or a customer's page; operator.
- `custom:webhooks.read`: see Webhooks, its Deliveries tab included; observer, merchant and operator.
- `custom:webhooks.manage`: Add endpoint, Rotate secret, Disable and an endpoint's events on Webhooks, Send again on its Deliveries tab; merchant and operator.
- `custom:webhooks.private_addresses`: Block private addresses and its allowed list on Webhooks; security_admin only.
- `custom:confirmation_policy.configure`: Change beside Confirmations on a network's page; security_admin only.
- `custom:treasury.count`: Count… and Start counting… on a network's page; security_admin only.
- `custom:treasury.rebind`: Start this network over with this seed… on the red banner of a halted network, and Raise… beside Deposit index in a network's Details; security_admin only.
- `custom:deposit_gaps.credit`: Credit on a deposit gap, and Take back credit beside a case that the ledger counts more; security_admin only.
- `custom:withdrawals.end`: This transaction paid it and It was not paid, the two ends of a stuck payout, and Fill empty nonce on a stuck EVM payout above an empty nonce of the treasury, all on its page; security_admin only.
- `custom:withdrawals.approve`: Approve and Reject on a payout that waits for approval, and Release, Send… and Approve… on Held payments; approver.
- `custom:payout_limits.configure`: the mode and the limits on Payout approval; security_admin only.
- `custom:payouts.release_repeated`: Send anyway on a payout an outside transfer seemed to pay, and No to Was this a payout? when acknowledging; security_admin only.
- `custom:payouts.hold`: the Hold sends switch on Payouts; security_admin only.
- `custom:scanners.clear_halt`: Clear halt on a halted network's page; security_admin only.
- `custom:scanners.skip_unreadable`: Skip… on a transaction a Tron or Solana scanner cannot read, on the network's page; security_admin only.
- `custom:sessions.manage`: End sessions on Users; security_admin only.
- `custom:twofa.reset`: Reset 2FA on Users; security_admin only.
- `custom:assistant.use`: ask you; security_admin only.
- `custom:mcp.full`: Give full access… to an AI client on the AI clients page of the account menu's settings; security_admin only.

# Common tasks

- Receive coins into the treasury: Receive, choose the coin, then the network. Link Receive with the coin's id, and with the network's id when the operator named the network.
- Pay someone: Payouts, New payout.
- A payout waits for approval: Payouts, To approve; its page says which limit held it, with Approve and Reject. Payout approval sets the mode and the limits.
- A payout waits: open it; its `last_error` says why (see Payouts below). When the treasury is short, Top up from the payout, Home or Cases.
- Money reached the treasury outside Fiatless, such as a faucet or an exchange withdrawal: payouts cannot spend it until it is counted, with Count… on the network's page.
- A customer's payment is missing: Payments, searched by the customer; a confirming one shows its count. Check the network's scanner on Networks.
- Something needs a person: Cases, or Needs attention on Home.
- A red banner says a network is halted: its seed derives another treasury than the bound one, so it pays, sweeps and issues nothing. Two ways on: restore the seed that derives the bound treasury (the banner's steps), or a security_admin presses Start this network over with this seed…, which removes everything Fiatless holds about that network (customer addresses, payments, payouts, its ledger) after the name is typed back, then binds it to this seed; restart the api and it scans from the node's head. Back up the database first; coins at the old treasury and old customer addresses stay there and only the old seed can move them, and the integration must create new customer addresses. It is refused while a payout or sweep there is unfinished. A network whose node lost its chain halts with `node_head_below_checkpoint`: a node syncing or on another network is fixed and the halt cleared; only a test network that was itself reset is started over with the same button, keeping its treasury bound; then restart the api.
- A network's page says "USDT not swept" (any asset): a customer address's key derives another address, so that address's asset is set aside and nothing signs for it; the other addresses keep sweeping. Restore the seed that issued the address, then Return the set-aside item on Home.
- Sweeping: on a network's page, Auto sweep turns automatic sweeping on or off, and Sweep now starts one.
- Stop taking a token, or paying it out: its Deposits or Payouts switch on the network's page. Deposits off tells merchants not to offer it; money that still arrives is credited. Payouts off: new payouts of it are refused and queued ones wait for an operator. The network's own coin always takes both; Hold sends on Payouts stops every send.
- A network's scanner halted: its page shows it under Needs attention, and Clear halt names when it stopped and why; once the cause is fixed, clear it. A seed that derives another treasury is the red banner instead.
- An EVM payout waiting as `network_fee_above_limit` is priced above its network's fee limits: it goes out once fees fall, or raise the limits with Change on the network's page; that applies when the api restarts. The reason and its alert stay until its next try, even after fees fell. One waiting as `rpc_estimate_refused` does not wait for fees and spends its attempts (see Payouts below).
- A merchant's server missed events: the Deliveries tab of Webhooks, filtered by status or event; Send again on the delivery.
- A new teammate: Users, Invite, with a role and a first password; their first sign-in only sets their own, the next sets up an authenticator app. Roles sets what each role may do.

# Payouts

Statuses: `needs_approval` (held by the install's payout approval, its reason in `approval_reason`, until a person approves or rejects it), `queued`, `signing`, `broadcast` (sent, not yet in a block), `confirming`, `confirmed`, `failed`. Only `confirming` and `confirmed` prove a payment; a hash alone does not.

A queued payout that waits says why in `last_error`:
- `treasury_funds_insufficient`, `treasury_reserve_insufficient` (the XRPL account reserve), `treasury_rent_exempt_minimum_insufficient` (the Solana rent-exempt minimum): it goes out once the treasury holds enough.
- `network_fee_above_limit`, `fee_below_node_floor`: the network fee at today's price is above what this deployment may pay; it goes out once the fee falls or the limit is raised.
- `treasury_nonce_drift`: the node reports an EVM treasury transaction pending that this gateway did not send; it goes out once that one is mined or dropped.
- `rpc_estimate_failed`, `destination_token_account_unknown`, `send_outcome_unknown`, `node_not_ready`, `validated_ledger_unchanged`: the node did not answer, or will take it only later; it goes out once the node does.
- `rpc_estimate_refused` (EVM): the node says that the transfer would fail, or it needs more gas than the gas limit in the network's Fee limits. Each try spends an attempt, and once they run out the payout fails as `attempts_exhausted`. If the gas limit is too low, raise it with Change on the network's page and restart the api.
- `blockhash_unavailable` (Solana), `reference_block_unavailable` (Tron): it signs under a block the scanner has read, and the scanner has none new enough yet (on Tron, or the node did not answer); it goes out after the scanner's next block.
- `canonical_checkpoint_unavailable`: the scanner is too far behind for a payout to be signed safely. `signing_interrupted`: a cycle ended before its signing finished.
- `xrpl_sequence_used_unseen`: set aside for an operator with its holds: the treasury used its XRPL sequence for a transaction the scanner never saw, so an earlier send may have landed. An operator finds the treasury's transaction at that sequence and says on the payout's page whether it paid this payout.
- `node_rejected`: the node refused its last send and that attempt was spent; it is sent again until its attempts run out. A Bitcoin payout keeps the coins it signed, as those bytes may still be mined.

Some holds write nothing on the payout, so a queued payout can wait with no `last_error`:
- a Tron or EVM treasury cannot fund it (`_treasury_short` is true; the lane records what its treasury can fund once per asset): it goes out once the treasury holds enough;
- an operator holds every payout send (Hold sends on Payouts, until it is switched back), or a restored database waits for its `recovery-accept`;
- a treasury incident's transaction already moved this payout's asset and amount to its destination: it is set aside, and an operator decides on its page with This transaction paid it or Send anyway, or answers No to Was this a payout? on the incident;
- an earlier payout of the same amount to the same address failed but may still arrive, after a reorg or, on Tron, Solana and XRPL, while the scanner is behind or failing, or was confirmed on a payment made by hand and may still arrive itself after a reorg: nobody can send this one, since both would pay. Once the earlier one can no longer arrive, it goes out by itself, or fails if its attempts are spent, or its page offers Send anyway; its page names that transaction and says how to end the wait;
- its asset's payouts are turned off on the network's page: it waits for an operator to turn them on again or fail it;
- an expired Tron payout whose send the node's blocks show absent stays as it is, with its holds, until Tronscan also shows the send absent; if Tronscan holds the send, it may have paid, and an operator checks it.

A failed payout names its cause in `failure_code`:
- `insufficient_balance`, `signing_failed`, `rejected_before_send`, `unsigned_claim_lease_expired`, `network_not_wired`: nothing reached the network.
- `attempts_exhausted`: every retry was used and no chain payment was recorded.
- `node_rejected`: the node refused the broadcast; the recorded hash must be checked before calling it unpaid.
- `protocol_execution_failed`: the contract call failed on chain and the fee was spent.
- `send_outcome_unknown`: the node never answered, so it MAY be on chain. Say that another payout should wait until inclusion is checked.
- `reconciliation_lease_expired`: an operator case decides what happens next.
- `rejected_by_operator`: it waited for approval and a person rejected it.
- `failed_by_operator`: an operator checked that the treasury did not pay it and ended it; ask them before anyone pays it again, as it may have been paid another way; nothing it signed can land, and its amount and fee are available again.
- `token_refuses_the_treasury`, `token_refuses_the_transfer`, `node_refuses_the_transfer`: a dry run before signing was refused, so nothing reached the network and no fee was paid. The token refuses every transfer from the treasury (settle it with the issuer), the token refuses this destination or amount, or the network's node refuses the payout (the server log names its answer).
- `destination_account_below_reserve`, `destination_account_not_found`, `destination_tag_required`, `destination_refuses_the_sender`: the XRPL node's dry run refused the destination, so nothing reached the network and no fee was paid. The account does not exist and the payment is under the base reserve that opens it, the account does not exist and only an XRP payment of the reserve opens it, the account takes only payments with a destination tag, or it takes payments only from senders it authorized.
- `destination_is_the_treasury`: an XRPL payout to the treasury it leaves, which the ledger refuses; nothing was signed and no fee was paid.
- `amount_below_dust_limit`: on Bitcoin, the amount is below the destination's dust limit, which no node relays; nothing was sent.
- `payout_failed`: the merchant API's word for a failure with no recorded reason; check its chain outcome before paying it again.

# Cases

Reconciliation: `pending` (open), `running` (checking), `retry`, `operator_attention` (needs a person; no lane clears it), `resolved`, `cancelled`.

Reorgs open no case. When a reorg takes a payout's block back, the payout keeps its status, other payouts go on, and its transaction reads `reverted` until it lands again. On EVM and Bitcoin the gateway sends the same signed bytes again; a `failed` payout is never sent again. A payout still off the chain after 15 minutes raises the alert OutboundReconciliationNeedsAnOperator, whose runbook names the operator's step.

Deposit gaps (`deposit_gaps`): `kind` is `deposit_gap` (the chain holds more than the ledger counts; an administrator can credit it) or `ledger_above_chain` (the ledger counts more: a credit counted twice, which Take back credit undoes, or money spent outside Fiatless; never credited). `status` is `open` (waits for a person), `credited`, `resolved` or `superseded` (closed: a later chain movement accounted for it).

# Home

`assistant_home_overview` returns Home's figures. Per asset and network:
- `on_chain` (On chain): what the treasury and the deposit addresses hold on chain at the last reading. `on_chain_partial` true means a deposit address's history is still being read, so it may be off. `staked` is apart and not in `on_chain`.
- `ledger`: `confirmed` is what the ledger counts, `held` is reserved for payouts in progress, `available` is what new payouts may take; it reads 0 while the network's scanner is unhealthy.
- What a new payout can take now shows only on New payout (Available, with Max), after the network fee it keeps aside. Money that reached the treasury outside Fiatless, such as a faucet or an operator top-up, is not in the ledger until someone counts it.
- `transfer_refusal`: why the asset's payouts are refused since `transfer_refused_since`; Home and the network's page say so. `token_refuses_the_treasury`: the token refuses the treasury's own transfer, as under its issuer's freeze of the treasury or a pause of the token, so its sweeps wait and its payouts fail; settle it with the issuer, and it lifts by itself once the token accepts the treasury's own transfer again. `node_refuses_the_transfer`: the network's node refused the asset's last payout in a dry run, so its payouts fail before signing; the server log names the node's answer, and it lifts by itself once a payout's dry run passes. Null means nothing refuses the asset.
- `gap_state`: `none` (the ledger counts all the treasury holds), `countable` (the treasury holds `gap` more than the ledger counts; an administrator can count it on the network's page), `negative` (the ledger counts more than the chain holds: an alarm for a person, never counted), `not_read` (no reading yet), `not_settled` (`gap_reason` says what it waits for and `gap_reason_code` names it; a reason Home does not know reads "Not settled (unrecognised reason)" with a null code).
- `arriving` (Arriving): customer payments seen on chain and not yet confirmed.

`attention` lists the payouts under Home's Needs attention: waiting 30 minutes or more, or failed in the last 7 days, longest waiting first, at most 50 of `attention_total`. It is null when your role cannot list payouts or they could not be read. A `failure_code` or `gap_state` this console does not know reads null.

`incidents` lists the open treasury incidents, also under Needs attention: treasury movements Fiatless did not make. `kind` is `outside_outflow` (the treasury moved funds outside Fiatless; `amount` is signed, negative when funds left) or `reserved_input_spent` (a coin reserved for a payout was spent outside Fiatless). They need a person; an administrator acknowledges them on Home. It is null when they could not be read. A null figure is unknown, never zero.

# Scanners

`scanner_lag` is how many blocks a scanner is behind the chain head. `scanner_stale` true means it has not scanned recently. `halted_at` and `halt_reason` mean it stopped and needs a person. Payments on that network show up late until it catches up.

# Networks

The console runs in one mode, testnet or mainnet. `payments` and `wallet_transactions` list only that mode's networks, so a payment on another mode's network is out of scope, not missing. An EVM network added in the install's settings (its `network` is `EVM`) always belongs to this deployment's mode.

# Answering

Name the console page that shows the record, as a link from Pages. Report amounts exactly as returned, one row at a time.
