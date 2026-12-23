---
title: "Releases"
---

# Releases

What each release changes for an operator. Read a release's entry before you deploy it
([Upgrades](../install/deploy.md#upgrades)).

## What an entry says {#entries}

Each release's entry names:

- **its schema**: the versioned migrations it adds, in order, each by its file name, and whether replicas of the
  release before it may run beside it while it deploys. `fiatless migrate` applies them, then each function, view and
  trigger definition whose text changed;
- **its settings**: new ones, changed defaults, and removed ones, which the api then ignores;
- **what you will see change**: in the console, the API, the webhooks, the alerts and the logs;
- **what to do**: before the deploy, after it, and to roll it back. Rolling back past a release that adds migrations
  needs its pre-upgrade dump ([Rollback](../install/deploy.md#rollback)).

A release is named by its version, `vMAJOR.MINOR.PATCH` (a pre-release adds `-rc.N`), its image's tag is that version
without the `v`, and its entry names the schema version it brings.

## The first release {#first-release}

**Schema.** The v1 baseline, `208_baseline`, then `209_an_address_history_covers_what_it_accepts_and_a_seed_issues_each_index_once`,
`210_an_ai_client_connects_to_the_console_over_mcp` (the console's table of AI client connections),
`211_a_coin_keeps_its_daily_close_and_a_usd_rate_when_it_was_taken` (each coin's daily USD close, which the treasury
charts value a past day with), `212_a_wallet_keeps_its_last_activity` (each wallet's last activity, which the Wallets
list sorts by), `213_a_pending_payments_own_spend_verdicts_are_kept` (each pending transaction's own-spend verdicts,
which the console's Payments read by key, and an index on pending senders),
`214_a_treasury_short_of_a_token_is_recorded_once_per_token` (what a Tron or EVM payout lane last read its treasury can
fund, one row per asset, from which a payout's wait for funds is named),
`215_a_network_keeps_where_its_block_prune_stopped` (where each network's block prune stopped, so a run no longer reads
every block it kept), `216_a_payout_to_an_address_the_install_has_not_paid_waits_past_a_daily_budget` (the payout
approval's budget for addresses the install has not paid, and the mark each payout keeps of whether its address was
new), `217_the_api_deletes_only_where_its_code_does` (the api's role may no longer delete payouts, ledger rows and
the other money records no part of the api deletes), `218_the_transactions_list_reads_its_page_by_an_index` (the index
the merchant API's transactions list reads newest first) and
`219_a_new_tag_at_a_paid_address_is_found_by_the_index` (the index that finds the payouts to one destination tag):
schema version 219. A new install applies all twelve at its first start, then every definition. A database from a build
before the baseline is not upgraded: `fiatless migrate` refuses a version this binary does not ship. Such an install
starts on a new database ([A new database](../install/deploy.md#new-database)). Replicas of a build before `215` may
run beside one after it while it deploys: their prune ignores the table, and the counts it keeps settle at the end of
the next round of kept blocks.

**Database.** PostgreSQL {{ facts.postgres_floor }} or later ([PostgreSQL versions](../install/deploy.md#postgresql-versions)).

**Image.** One image, `FIATLESS_IMAGE`, runs every part: the one-container start, or the production composition's
migrate job, api and console.

**Behaviour.** Mainnet and testnet behave the same: every console door and every refusal at start works in both
modes, the node transport rule apart ([MODE](../install/configuration.md#mode)).

**Known limits.**

- The api holds the seeds: no external signer (MPC, an HSM or a signing service) yet.
- One person approves a held payout; there is no second approver.
- Fiatless notifies nobody by itself: route its alert rules to a person ([Monitoring](../connect/monitoring.md)).
- The API limits no request rate: limit it at your TLS terminator.
- One merchant per install.
- Bitcoin, Solana and XRPL payouts and sweeps have passed acceptance on their test networks only.
