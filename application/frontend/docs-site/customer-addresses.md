# Customer addresses

Call `createWallet` with a `network_id`, the customer's `external_id` and the `asset_ids` to accept. The address is ready when `wallet.activated` arrives; read it with `getWallet`.

<StatusRail family="wallet" current="queued" />

`createWallet` answers `202` with `status: "queued"` and `address: null`. The install then allocates the address, retrying on its own before it gives up.

`wallet.activated` carries no address, so call `getWallet` when it arrives. Polling `getWallet` until `status` is final works too.

| Rule | Result |
|---|---|
| One address per network and `external_id` | A second `createWallet` gets `409` with `resource_conflict`, even after a failure |
| The same `Idempotency-Key` and body | The first response again, not a second address |
| Each asset is `active` and allows `deposit` on that network | Otherwise `422` with `asset_unavailable` |

::: warning
Only assets in `asset_ids` are credited automatically. Another active asset of the network sent to the address stays there, and the operator is alerted: they either credit it to the customer or set it aside. A token the network starts accepting after it was sent is alerted once the operator enables it. Once credited, the asset joins the address's `asset_ids`, and each payment of it arrives as a usual `transaction.confirmed`; transfers the install itself makes to the address, such as network-fee top-ups, are never credited to the customer. Anything else sent to the address is not credited.
:::

## When allocation fails

`status` becomes `failed`, `failure` gives the reason, and `wallet.allocation.failed` is sent. The `external_id` stays taken on that network, so use a new one to try again.

## Find an address

`listWallets` with `external_id` returns a customer's addresses, one per network. `getWallet` returns one by its `id`. [Wallet events](/webhooks/events/wallet) lists every `wallet.*` event.
