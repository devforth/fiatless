# Customer addresses

Call `createWallet` with a `network`, by its code or its id, the customer's `external_id` and the `asset_ids` to accept. The address is ready when `wallet.activated` arrives; read it with `getWallet`.

<StatusRail family="wallet" current="queued" />

`createWallet` answers `202` with `status: "queued"` and `address: null`. The install then allocates the address, retrying on its own before it gives up. While the operator recovers the install's database after a restore, no address is allocated: the request waits in `queued`, spending no retry, until the recovery ends.

`wallet.activated` carries no address, so call `getWallet` when it arrives. Polling `getWallet` until `status` is final works too.

| Rule | Result |
|---|---|
| One address per network and `external_id` | A second `createWallet` gets `409` with `resource_conflict`, even after a failure |
| The same `Idempotency-Key` and body | The first response again, not a second address |
| Each asset is `active` and allows `deposit` on that network | Otherwise `422` with `asset_unavailable` |

On Bitcoin every address has the install's one type: `p2tr` (the default), `bech32` (P2WPKH) or `p2sh` (nested segwit, which any wallet can pay). Omit `address_type`, or send that type. A legacy (P2PKH) address is never issued: its signature does not commit to the coin's amount, so a lying node could make the install pay the difference as fee. Payouts to legacy addresses work as usual.

::: warning
Only assets in `asset_ids` are credited automatically. Another active asset of the network sent to the address stays there, and the operator is alerted: they either credit it to the customer or set it aside. A payment of a token the network has listed but not yet enabled is alerted once the operator enables it; one sent before the token was listed is not alerted. Once credited, the asset joins the address's `asset_ids`, and each payment of it arrives as a usual `transaction.confirmed`; transfers the install itself makes to the address, such as network-fee top-ups, are never credited to the customer. Anything else sent to the address is not credited.
:::

An XRPL address has no account until a payment of at least the network's base reserve creates one, 1 XRP on mainnet when this was written. A smaller first payment fails on the network: the payer loses only the network fee, nothing arrives, and no event is sent. Ask payers to send at least the reserve first.

## When allocation fails

`status` becomes `failed`, `failure` gives the reason, and `wallet.allocation.failed` is sent. The `external_id` stays taken on that network, so use a new one to try again.

## Earlier transactions

Once the address is active, the install reads its earlier transactions, in one or more reads. Their `wallet.history_sync.queued` events can arrive a moment before `wallet.activated`: accept them for an address you requested. Each `wallet.history_sync.*` event reports one read, named by its `history_job_id`, so the newest one need not be the address's history status: a read can complete after another one has failed. The address's history status is `history_sync.status` in `getWallet`.

A new address has no earlier transactions, unless the operator rebuilt the install from a seed an earlier install used: then the address's payments from before your `createWallet` are read too, and each arrives as a `transaction.confirmed` naming your new customer, though that customer never sent it. Ask your operator before you credit payments on an install rebuilt that way.

## Find an address

`listWallets` with `external_id` returns a customer's addresses, one per network. `getWallet` returns one by its `id`. [Wallet events](/webhooks/events/wallet) lists every `wallet.*` event.
