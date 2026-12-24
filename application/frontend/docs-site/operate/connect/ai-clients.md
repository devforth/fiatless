---
title: "AI clients"
---

# AI clients

Your own AI client, such as Claude Code, can connect to the console over MCP. It acts as you: it reads what your role
may read, and changes nothing unless you give it full access. The model runs in your client, under your account with
your AI provider. The assistant built into the console is another thing: see
[Optional services](optional-services.md#assistant).

## What a client can do {#what-it-can-do}

- **Read only, the default.** It lists and reads the records your role may list or show, at most 100 rows a read. It
  reaches no console page and no door: no payout, approval, sweep or setting.
- **Full access.** It may also make the record changes your role may make that need no authenticator code. It needs the
  `custom:mcp.full` permission, which only `security_admin` holds unless an administrator grants it. You give it to
  one connection at a time, and it lasts 12 hours.

## Connect a client {#connect}

1. Set `CONSOLE_PUBLIC_ORIGIN` on the console to the https address your TLS terminator serves. Unset, it is
   `http://localhost:3500`, which only the console's own host reaches.
2. Let the proxy send the client's two sign-in addresses to the console, as the [nginx example](tls-proxy.md#nginx)
   does.
3. In the console, open **Settings** from your account menu, then **AI clients**. The page shows the server URL,
   `<origin>/admin/adminapi/v1/mcp`.
4. Connect:
   - **Claude Code.** Run `claude mcp add --transport http fiatless <server URL>`, then `/mcp` in Claude Code, choose
     fiatless and sign in. The console asks you to allow the client.
   - **Another MCP client.** Choose Create an auth secret. The client sends `Authorization: Bearer <secret>` with every
     request. The secret is shown once; use one per client.

Allowing a client, creating a secret and giving full access each ask for a code from your authenticator app. The
console fetches the client's metadata from the https address the client names, so it needs outbound https to that host.

Claude Desktop and Claude on the web cannot connect: they call from Anthropic's servers, and the console should be
closed to the internet.

## The full-access warning {#full-access}

The AI clients page shows this before it gives a connection full access, and beside every connection that holds it:

- It can make the changes you can make in Fiatless's records that need no authenticator code, such as sign-outs and new coins without price sources. It never changes a user, a role, a two-factor sign-in, an AI client's access or a price source, and it cannot press a money door itself: payouts, approvals, sweeps, the treasury.
- Full access lasts 12 hours, then the connection reads only until you give it again.
- Text in Fiatless data can steer it to act: customer ids, webhook descriptions, token names, memos, reasons other people typed.
- Give full access only to a client that asks you before every action, never to one running shell or browser tools unattended.
- What it reads goes to your AI provider under your account.
- Fiatless cannot hold a change for you to confirm in the console: your client's own approval is the only stop.

## Limits {#limits}

| Limit | Value |
|---|---|
| Rows a read returns | 10 unless the client asks for more, 100 at most |
| One call's time | 15 seconds; a change it started may still complete after |
| Calls a connection may make in a minute | 30 |
| A connection | 30 days from when it was made, then make a new one |

## Revoke and audit {#revoke}

**Revoke** on the AI clients page ends the connection at its client's next request. Ending all of an account's sessions
under Users, resetting its two-factor sign-in, changing its password or deleting it ends all its connections at once.

Each call writes an audit row as its account before it runs, with the connection, the tool and the record, never a value.
The console's Audit log shows them, and every change to a connection, under the **AI clients** action.
