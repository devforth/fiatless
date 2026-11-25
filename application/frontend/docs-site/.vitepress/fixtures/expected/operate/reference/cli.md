---
title: "CLI"
---

# CLI

`fiatless <command> [flags]`

With no command, fiatless runs the server.

## Operator actions (each records an audit row)

### clear-halt {#clear-halt}

Return a halted scanner to service.

| Flag | Meaning |
|---|---|
| `-checkpoint <uuid>` | the halted row |
| `-as <outcome>` | resolved \| cancelled |

### history {#history}

Show each network's history.

## Recovery after a restore

A restore forgets what came after its point.

### bind-treasury {#bind-treasury}

Bind a treasury.

| Flag | Meaning |
|---|---|
| `-deposit -withdraw` | both switches |
