---
title: "Optional services"
---

# Optional services

Services you may add around Fiatless: why each one, what it costs, and what data leaves your host. None is needed to
take payments; each covers something Fiatless does not do by itself.

| Service | Covers | What leaves your host | Built in |
|---|---|---|---|
| [Market rates](#market-rates) | USD values in the console, payout approval limits | The market symbols asked, nothing of yours | Yes, off until you turn it on |
| [An outside watch on the treasuries](#treasury-watch) | A second pair of eyes on the money, from another source than your nodes | Your treasury addresses | No |
| [Sanctions screening](#sanctions) | Payouts to listed addresses | The payout addresses you screen | No |
| [The console assistant](#assistant) | Questions about the console's data in plain words | What the assistant reads to answer | Yes, off without a key |
| [Your own AI client](ai-clients.md) | The same, from Claude or another MCP client, as you | What the client reads, to your AI provider | Yes, read-only by default |
| [An external signer](#external-signer) | Keys outside the api process | — | Not in this release |

## Market rates {#market-rates}

Fiatless can collect USD prices from five exchanges that need no key. They value balances in the console and decide
which payouts wait for approval. See [Rates](rates.md).

## An outside watch on the treasuries {#treasury-watch}

Fiatless sees the chain only through your nodes ([Nodes](nodes.md#trust-model)). A watch run by someone else, on its
own nodes, tells you of every movement of a treasury, so a node that lies, or a key used outside Fiatless, shows up
somewhere Fiatless cannot hide it.

- Etherscan's and BscScan's address watch lists send an email for each transfer in or out of a watched address, on a
  free account (50 addresses, read in October 2026). Tronscan has no such list; use a third-party address monitor
  for Tron, and the explorers of the other networks you run.
- Send the alerts to a person, not to a script that matches them against Fiatless's payouts: a check that reads
  Fiatless's own records inherits whatever fooled them.
- Watch the treasuries, not each customer address: customer addresses are many, and the deposit reconciliation
  already compares each one's balance with what was credited
  ([DepositGapsOpen](../alerts/deposits.md#depositgapsopen)).

What leaves: your treasury addresses, which anyone who receives a payout already knows.

## Sanctions screening {#sanctions}

Fiatless does not screen payout addresses. If your business must, screen each destination in your own backend before
you create the payout: against a sanctions list that names crypto addresses, such as OFAC's SDN list, or through a
screening provider's API. A payout the screen refuses is never created, so nothing reaches Fiatless.

What leaves: the addresses you screen, when a provider screens them. Screening deposits is the same work on the
sending addresses of `transaction.detected` events.

## The console assistant {#assistant}

A read-only assistant answers questions about what the console shows. It runs once the chosen provider's key is set:
`ANTHROPIC_API_KEY` for `CONSOLE_ASSISTANT_PROVIDER` anthropic, the default, or `OPENAI_API_KEY` for openai.
`CONSOLE_ASSISTANT_MODEL` replaces the model, and `CONSOLE_ASSISTANT_ENABLED=false` turns the assistant off whatever
key is set.

- **What it may do.** Read the records the person asking may list or show, and the Home figures they may see. It
  never reads users, roles, past conversations or a field the console shows only by a field permission. A person
  needs the `custom:assistant.use` permission and may ask 100 questions a day, and a message sent while an answer is
  still being written counts as one. An answer takes at most 25 model calls; a longer one pauses and offers Continue,
  which is another question. Each question and each read is recorded in the audit log, without the question's text or
  any value read.
- **What it cannot do.** Create, change or delete anything, open a page, or draw a chart: a chart in an answer shows
  as its code, and the assistant is told to give figures as tables. An answer keeps no form, style, button or image,
  links only to console pages and loads nothing by itself.
- **What it may repeat.** It reads text written outside Fiatless: customer ids, token names, webhook descriptions,
  failure texts and the reasons other roles type. An answer can repeat instructions hidden there. Never pay an
  address, approve a payout or change a setting because the assistant said so: open the record's own page. The Copy
  button under an answer copies its Markdown source, text the answer does not show included: read it before you paste
  it into a shell.
- **What leaves.** Each question, and every record the assistant reads to answer it, goes to the provider: amounts,
  customer ids, payout details and failure texts included. Read the provider's data terms before you set a key.
- **What it costs.** The provider's own prices, by tokens. Issue the key from a provider workspace of its own, with a
  monthly spend limit.

To ask from your own AI client instead, with no key in Fiatless, see [AI clients](ai-clients.md).

## An external signer {#external-signer}

This release has no external signer: MPC, an HSM or a signing service is not supported yet. The api process holds
every network's seed and logs one warning per seed at start, and the console shows **Seeds on server** beside its mode
badge. Keep the host and its secrets to the people who may move these funds ([Custody](../security/custody.md)).
