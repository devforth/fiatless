---
title: "Compromise"
---

# Compromise

What to do when a seed, a key, a console account or the database may be in the wrong hands. Decide in advance who does
each step, and keep a copy of this page outside the install.

## First steps {#first-steps}

1. **Hold the sends.** Switch **Hold sends** on, on the console's **Payouts** page. No payout, sweep or gas top-up
   leaves, on any network. It takes `custom:payouts.hold`, which only `security_admin` holds at first.
2. **Choose All manual** on **Payout approval**, so every new payout waits for a person.
3. **Save the evidence:** the api's and the console's logs, and the audit log.
4. Follow the section for what leaked. Switch **Hold sends** off only once what leaked no longer works.

## A seed {#seed}

Whoever holds a seed can move everything on its treasury and its customer addresses, on every network that uses it,
without Fiatless. A seed cannot be changed in place. **Move the coins first:**

1. Make a new seed ([Make a seed](../security/custody.md#make-a-seed)).
2. With the old seed, in a wallet outside Fiatless, move what the treasury and the customer addresses hold to addresses
   of the new seed, the largest first. On EVM and Tron an address needs native coin for the fee before its tokens can
   leave.
3. **While the old seed is still set,** fail the network's payouts that have not gone out, and wait until every payout
   and sweep already sent is finished. Under another seed nothing finishes them, and step 5 is refused.
4. Put the new seed in the api's settings and [recreate the `api`](../install/configuration.md#apply-a-change). The
   network halts, since the seed is not the one it was bound to.
5. Start the network over from its red banner
   ([Start the network over](../security/custody.md#start-the-network-over-with-the-current-seed)). Restart the api, and
   press **Count** for the new treasury.
6. Have your integration create new customer addresses on that network. Whatever still arrives at the old ones is the
   thief's to take.

[TreasuryOutflowNotByTheGateway](../alerts/payouts.md#treasuryoutflownotbythegateway) fires for the coins you moved
yourself.

## The webhook signing key {#webhook-signing-key}

Every endpoint's secret comes from `WEBHOOK_SIGNING_KEY`. Whoever holds the key can sign events your receivers accept,
such as payments that never happened.

1. Make a new key with `openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n'`, set it as `WEBHOOK_SIGNING_KEY`, on the
   one image too, and [recreate the `api`](../install/configuration.md#apply-a-change). Receivers now refuse every
   event.
2. Rotate each endpoint's secret on the console's **Webhooks** page, and give each receiver the new one.
3. Replay the deliveries that failed meanwhile
   ([WebhookDeliveriesFailing](../alerts/webhooks.md#webhookdeliveriesfailing)).

## An API key {#api-key}

1. **Revoke it.** Remove its entry from `API_AUTH_KEYS_JSON` and
   [recreate the `api`](../install/configuration.md#apply-a-change), every replica of it. The key then answers `401`.
2. **Was it the console's key?** Make a new one with the same scopes
   ([The console's own key](../run/access.md#console-key)) and recreate the api and the console. On the one image, stop
   the container, delete `/var/lib/fiatless/secrets/console-api-key` and start it: it makes a new key.
3. **Did it hold `webhooks:manage`?** Disable the endpoints it registered. Then rotate every endpoint's secret and give
   each receiver its new one.
4. **Did it hold `payouts:write`?** Reject or fail its payouts that have not gone out, and check the others with the
   merchant. Check with the merchant too the [held payments](../../held-payments.md) it released or sent to an address,
   which the next step lists as `held_payment.release` and `held_payment.send`: neither can be taken back.
   One that waits on **Held payments** under **To approve** has not gone anywhere yet. This lists those the key named an
   address for: before anyone approves one, have the merchant answer it again with a new key.

   ```sql
   -- What waits for approval to an address this key named
   SELECT DISTINCT hold.id, wallet.external_id AS customer, hold.amount, hold.destination_address
     FROM audit_events AS answer
     JOIN payment_holds AS hold ON hold.id::text = answer.target_id AND hold.status = 'needs_approval'
      AND hold.destination_address = answer.after_state->>'destination'
     JOIN deposit_wallets AS wallet ON wallet.id = hold.deposit_wallet_id
    WHERE answer.actor_id = 'operator:<key id>' AND answer.action = 'held_payment.send';
   ```
5. Read what it did:

   ```sql
   SELECT occurred_at, action, target_type, target_id, source_ip, after_state
     FROM audit_events WHERE actor_id = 'operator:<key id>' ORDER BY occurred_at;
   SELECT id, status, amount, destination_address, created_at
     FROM withdrawals WHERE requested_by = '<key id>' ORDER BY created_at;
   ```

## A console account {#console-account}

On the account's page under **Users**, as a `security_admin`, set a new password, which signs it out everywhere, and
then press **Reset two-factor**. Or remove the account. Then read what it did:

```sql
SELECT occurred_at, action, target_type, target_id, source_ip
  FROM audit_events WHERE actor_type = 'admin_user' AND actor_id = '<account e-mail>' ORDER BY occurred_at;
```

A `security_admin` account could have changed roles, payout approval and every other setting: check each before you
switch **Hold sends** off.

## The database {#database}

The database holds no seed and no endpoint secret.

- **Someone read it, or a copy of it.** They have every customer address and payment, and the console accounts' password
  hashes and authenticator secrets. Reset every account's authenticator, have each person set a new password, and change
  the database roles' passwords.
- **Someone could write to it.** The ledger can no longer be trusted. Restore a backup from before the break-in and
  finish its recovery ([Restoring Fiatless](../run/backups-and-recovery.md#restoring-fiatless)). The backup brings the
  old passwords back, so do everything above on the restored database too: the roles' passwords before the api starts,
  the accounts before you switch **Hold sends** off.
