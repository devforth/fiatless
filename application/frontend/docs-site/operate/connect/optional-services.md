---
title: "Optional services"
---

# Optional services

None of these is needed to take payments.

| Service | What it adds | What leaves your host |
|---|---|---|
| [Market rates](rates.md) | USD values in the console and in the payout limits | Market symbols, nothing of yours |
| [An outside watch on the treasuries](#treasury-watch) | A second pair of eyes that does not depend on your nodes | Your treasury addresses |
| [The console assistant](#assistant) | Answers to questions about the console's data | What the assistant reads |
| [Your own AI client](ai-clients.md) | The same, from Claude Code or another MCP client | What the client reads |

Fiatless does not screen payout addresses against sanctions lists. If your business must, screen each address in your
own backend before you create the payout.

## An outside watch on the treasuries {#treasury-watch}

Fiatless sees the chain only through your nodes. A watch run by someone else shows a treasury movement that a lying
node, or a key used outside Fiatless, would hide.

- Etherscan and BscScan email you about each transfer of a watched address, on a free account. For Tron and the other
  networks, use a third-party address monitor.
- Send the alerts to a person, not to a script that reads Fiatless's own records.
- Watch the treasuries, not each customer address: deposit reconciliation already compares those
  ([DepositGapsOpen](../alerts/deposits.md#depositgapsopen)).

## The console assistant {#assistant}

A read-only assistant answers questions about what the console shows. To turn it on, set the provider's key on the
console: `ANTHROPIC_API_KEY`, or `OPENAI_API_KEY` with `CONSOLE_ASSISTANT_PROVIDER=openai`.
`CONSOLE_ASSISTANT_MODEL` replaces the model. `CONSOLE_ASSISTANT_ENABLED=false` turns the assistant off.

- **Who may use it.** A person with the `custom:assistant.use` permission, up to 100 questions a day.
- **What it reads.** The records that person may list or show, never users, roles or past conversations. It changes
  nothing. An answer takes at most 25 model calls; a longer one offers Continue, which counts as another question.
- **What leaves.** Each question and every record it reads, customer ids and amounts included, go to the provider. Read
  the provider's data terms before you set a key, and give the key a monthly spend limit.
- **Do not act on its word.** It reads text written by outsiders, such as customer ids and token names, and an answer can
  repeat instructions hidden there. Before you pay, approve or change anything, open the record's own page.
