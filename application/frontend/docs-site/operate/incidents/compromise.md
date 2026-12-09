---
title: "Compromise"
---

# Compromise

What to do when a seed, the webhook signing key, an API key, a console account or the database may be in the wrong
hands. Decide in advance who does each step, and keep this page where they can read it when the install is down.

## First steps {#first-steps}

1. **Hold the sends.** On the console's **Payouts** page switch **Hold sends** on, with a reason. No payout, sweep,
   gas top-up or Bitcoin consolidation is claimed until it is off, on every replica at once; requests still queue. It
   takes `custom:payouts.hold`, which only security_admin holds as seeded.
2. **Stop new payouts going out on their own.** On **Payout approval** choose **All manual**, so every new payout waits
   for a person.
3. **Keep the evidence.** Save the api's and the console's logs and the audit trail before anything rotates; the
   queries below read it.
4. Then follow the section for what leaked. Release **Hold sends** only once what leaked no longer works.

## A seed {#seed}

A seed is the network's custody: its treasury and every customer address derive from it, and it cannot be replaced
in place. Whoever holds it can move everything on those addresses, outside Fiatless, and on every network that shares
it. What you can do is move the coins first, then start the network over on a new seed:

1. Make a new seed ([Make a seed](../security/custody.md#make-a-seed)).
2. With the old seed, outside Fiatless, move what the treasury and the customer addresses hold to addresses of the
   new seed, the largest first. Each customer address pays its own fee: on EVM and Tron a token usually leaves an
   address only once it holds native coin for the fee.
3. Put the new seed in the api's environment and recreate the api. The network halts, since the new seed derives
   another treasury than the bound one, and every other network runs.
4. Start the network over with the current seed from the red banner
   ([Start the network over](../security/custody.md#start-the-network-over-with-the-current-seed)). It refuses while
   a payout or sweep on the network is unfinished: let each finish, or fail it, first. Read what it removes before
   you press it. Then restart the api, press **Count** on the new treasury, and have your integration
   create new customer addresses on that network.

Every other network on a seed of its own is untouched. A treasury moved by hand before the start-over raises
[TreasuryOutflowNotByTheGateway](../alerts/payouts.md#treasuryoutflownotbythegateway): it is your own move.

## The webhook signing key {#webhook-signing-key}

Every webhook endpoint's secret is derived from `WEBHOOK_SIGNING_KEY` and the endpoint's id, and Fiatless stores
none. Whoever holds the key and an endpoint's id, which the API, the console and the database show, can sign
events that endpoint's receiver accepts, payments that never happened included. Change it:

1. Generate a new key, an unpadded base64url secret of at least 32 bytes:
   `openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n'`. Set it in the api's environment and recreate the api. On
   the one image, which generated the key on its volume, set `WEBHOOK_SIGNING_KEY` in its settings file.
2. Every endpoint's secret has changed at once, and receivers refuse what is signed now. No call returns an
   endpoint's current secret: rotate each endpoint's secret on the console's **Webhooks** page (or
   `rotateWebhookEndpointSecret`) and give each receiver the secret the rotation returns.
3. Replay the deliveries that failed meanwhile ([WebhookDeliveriesFailing](../alerts/webhooks.md#webhookdeliveriesfailing)).

## An API key {#api-key}

A key works until its digest leaves `API_AUTH_KEYS_JSON`, whatever else you change. To revoke one:

1. Remove its entry from `API_AUTH_KEYS_JSON` and recreate the api: `docker compose --env-file
   /path/to/operator.env -f compose.yml up -d --force-recreate api` (a `restart` keeps the old environment). Every
   replica must be recreated; from then on the key answers `401`.
2. If it was the console's key, `FIATLESS_API_KEY`, give the console a new one: mint a key, put its digest in
   `API_AUTH_KEYS_JSON` with the same scopes, the key in `FIATLESS_API_KEY`, and recreate the api and the console. On
   the one image, which generated the console's key on its volume, stop the container, delete
   `/var/lib/fiatless/secrets/console-api-key` and start it again: a new key is generated and its digest replaces the
   old one.
3. If it held `webhooks:manage`, it could register endpoints that receive every event and rotate any endpoint's
   secret: disable the endpoints it registered, then rotate every endpoint's secret and give each receiver its new
   one.
4. If it held `payouts:write`, reject or fail the payouts it requested that have not gone out, and check those that
   did with the merchant.
5. Read what it did. Its calls name its id: `requested_by` on the payouts and customer addresses it created, and
   `operator:<key id>` on the audit rows of the doors it used:

   ```sql
   SELECT occurred_at, action, target_type, target_id, source_ip, after_state
     FROM audit_events WHERE actor_id = 'operator:<key id>' ORDER BY occurred_at;
   SELECT id, status, amount, destination_address, created_at
     FROM withdrawals WHERE requested_by = '<key id>' ORDER BY created_at;
   ```

## A console account {#console-account}

Sign the account out and reset its second factor on the console's **Users** page, as a security_admin, and remove the
account if nobody should hold it. Then read what it did: the console names the person on its own audit rows.

```sql
SELECT occurred_at, action, target_type, target_id, source_ip
  FROM audit_events WHERE actor_type = 'admin_user' AND actor_id = '<account e-mail>' ORDER BY occurred_at;
```

A security_admin account that leaked could have changed roles, payout approval and the other settings it may change:
check each before you release **Hold sends**.

## The database {#database}

The database holds no seed and no endpoint secret. A copy of it holds every customer address and payment, and the
console accounts' password hashes and second-factor secrets: reset every account's second factor, have each person
set a new password, and change the database roles' passwords. Write access as the schema owner can rewrite the
ledger past every rule: restore a backup from before the intrusion
([Backups and recovery](../run/backups-and-recovery.md#restoring-fiatless)) and follow its recovery, since what the
chain did since then is checked against the restored database there.
