# Customer addresses

Call `createWallet` with a `network`, by its code or its id, and the customer's `external_id`. It answers `201` with the address.

The address accepts every active asset of the network, one the operator enables later too. The body takes no `assets`: one that names them answers `400`. The address's `assets` lists the codes it accepts now.

While the operator recovers the install's database after a restore, `createWallet` answers `503` with `service_unavailable` and creates nothing; so does a network the install does not run now. Retry later.

A halted network issues no new address: `createWallet` answers `409` with `network_halted`, since a payment to it would not be credited. Addresses it issued before stay as they are. Ask the operator.

| Rule | Result |
|---|---|
| One address per network and `external_id` | A repeat answers `200` with the address as it is now, at any age |
| The same `Idempotency-Key` and body | The first response again, not a second address. The key is optional |

An address is issued to one customer only. EVM networks that share the install's seed give one address at an index, so
your customer's address on one of them is no other customer's on another; a payment sent to it on the wrong EVM network
is not credited to anyone, and the operator recovers it by hand.

On Bitcoin every address has the install's one type: `p2tr` (the default) or `bech32` (P2WPKH). `listNetworks` names it as the network's `address_type`. A legacy (P2PKH) address is never issued: its signature does not commit to the coin's amount, so a lying node could make the install pay the difference as fee. Payouts to legacy addresses work as usual.

::: warning
Only the network's active assets are credited. When the operator enables a token, its payments that reached the address after the operator added it are credited then, each with its usual `transaction.confirmed`; for one paid before that, ask the operator. Transfers the install itself makes to the address, such as network-fee top-ups, are never credited to the customer. Anything else sent to the address is not credited.
:::

An XRPL address has no account until a payment of at least the network's base reserve creates one, 1 XRP on mainnet when this was written. A smaller first payment fails on the network: the payer loses only the network fee, nothing arrives, and no event is sent. Ask payers to send at least the reserve first.

## Earlier transactions

The install then reads the address's earlier transactions. A new address has none, unless the operator rebuilt the install from a seed an earlier install used: then the address's payments from before your `createWallet` are read too, and each arrives as a `transaction.confirmed` naming your new customer, though that customer never sent it. Ask your operator before you credit payments on an install rebuilt that way.

## Find an address

`listWallets` with `external_id` returns a customer's addresses, one per network; with `address`, whose address it is, in any case on an EVM network. `getWallet` returns one by its `id`. [Wallet events](./webhooks/events/wallet.md) lists every `wallet.*` event.
