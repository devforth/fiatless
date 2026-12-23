---
title: "AI clients"
---

# AI clients

Your own AI client (Claude Code or another MCP client on your people's network) can connect to the console over MCP.
It acts as you: it reads what your role may read, and changes nothing unless you give it full access. The model runs
in your client, under your account with your AI provider; Fiatless holds no provider key for it. For the assistant
built into the console, see [The assistant](../run/access.md#the-assistant).

## What a client can do {#what-it-can-do}

- **Read only, the default.** A client lists and reads the records your role may list or show, with the same columns
  withheld, the same filters refused and the same bounds as the console; a read returns at most 100 rows. It reaches
  no console page and no door: no payout, approval, sweep, count, credit or setting. What it reads goes to your AI
  provider, and text in Fiatless data, such as a customer id, can steer a client that also has shell or browser tools.
- **Full access.** A client may also make the record changes your role may make that need no authenticator code,
  such as sign-outs and new coins without price sources. It never changes a user, a role, a two-factor sign-in or an AI
  client's access: those change in the console only. A price source change asks for a code, which a client cannot
  give. Full access needs the `custom:mcp.full` permission, which only `security_admin` holds unless an administrator
  grants it, and it is given one connection at a time, after the warning below. It lasts 12 hours.

Every connection reads only when it is made, a sign-in or a secret alike.

## Connect a client {#connect}

Open **Settings** from your account menu, then **AI clients**. The page shows the server URL,
`<origin>/admin/adminapi/v1/mcp`, where the origin is
`CONSOLE_PUBLIC_ORIGIN` ([Settings](../reference/settings.md)): the https origin your TLS terminator serves.
Unset, it is `http://localhost:3500`, which only the console's own host reaches.

- **Claude Code.** Run `claude mcp add --transport http fiatless <server URL>`, then `/mcp` in Claude Code, choose
  fiatless and sign in. The console asks you to allow the client.
- **Not Claude Desktop or Claude on the web.** Their custom connectors reach the URL from Anthropic's servers, not from
  your computer, so they work only with the console open to the internet. Keep it closed, and use Claude Code or
  another client on your people's network.
- **Another MCP client.** On the AI clients page, choose Create an auth secret. The client sends
  `Authorization: Bearer <secret>` with every request to the server URL. The secret is shown once; use one secret per
  client.

Allowing a client, creating a secret and giving a connection full access each ask for a code from your authenticator
app.

A sign-in uses OAuth with PKCE. When you open the page that asks you to allow the client, the console fetches the
client's metadata from the https address the client names, so it needs outbound https to that host; it refuses one on a
private or local network. The console returns its answer only to an address that metadata lists, exactly as listed: an
https address, or one on the client's own computer. Its access token lasts an hour and is checked against the
connection on every request; its refresh token lasts seven days and changes at each use.

Behind [your TLS proxy](tls-proxy.md), a client finds the sign-in under `/admin` and at two addresses outside it:
`/.well-known/oauth-protected-resource/admin/adminapi/v1/mcp` and
`/.well-known/oauth-authorization-server/admin/adminapi/v1/mcp`. Send those two to the console too. The proxy's example
lets only your people's network reach the console: a client running there, such as Claude Code, connects; Claude
Desktop and Claude on the web, which connect from Anthropic's servers, do not.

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
| Calls a client is told to make for one request before it asks you to go on | 10 |
| One call's time | 15 seconds; a change it started may still complete after |
| Calls one connection may make in a minute | 30; past that each call is refused until the minute frees. Each console process keeps its own count, which a restart clears |
| Full access | 12 hours from when you give it; then the connection reads only until you give it again |
| A connection | Signs in for 30 days from when it was made; then make a new one |

## Revoke a connection {#revoke}

- **Revoke** on the AI clients page ends the connection at its client's next request.
- Ending all of an account's sessions under Users, resetting its two-factor sign-in, changing its password or deleting
  it ends all its connections at once.
- Moving an account to a role without keys leaves its connections nothing to read, and taking `custom:mcp.full` from
  its role makes them read-only, both at their next request. Giving the key back gives full access back to the
  connections that had it.

## The audit log {#audit}

Each call writes a row as its account before it runs: `admin_console.mcp.read` or `admin_console.mcp.write`, naming
the connection, the tool and the record it names, never a value it read or sent. A call the limit refuses writes none,
nor does a call of a tool the connection does not have, such as a write by one that reads only: neither runs.
Making a connection, changing its access and revoking it are recorded too, as `admin_console.mcp_connections.create`,
`admin_console.mcp_connections.access` and `admin_console.mcp_connections.revoke`. The console records the end of full
access after 12 hours as `admin_console.mcp_connections.access_expired`, and the end of a connection after 30 days as
`admin_console.mcp_connections.expired`. When a refresh token is used a second time, a sign that someone else
holds it, the console ends the connection and records its own `admin_console.mcp_connections.revoke`. The console's
Audit log shows them all under the **AI clients** action.
