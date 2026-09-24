# Networks and assets

An install runs Bitcoin, EVM, TRON, Solana and XRPL networks, as its operator enables them. Amounts are decimal strings in the asset's own units, such as `"12.5"`, in the API and in events.

## Chain families

| Family | Native asset | Tokens for payments | Tokens for payouts |
|---|---|---|---|
| Bitcoin | BTC | None | None |
| EVM: Ethereum, BSC and networks the operator adds | ETH, BNB and others | `evm_erc20` | `evm_erc20` |
| TRON | TRX | `tron_trc20` | `tron_trc20` |
| Solana | SOL | None | `solana_spl` |
| XRPL | XRP | None | `xrpl_issued` |

Each asset's `capabilities` has the final word: `deposit` for payments and `withdraw` for payouts. Both are `false` unless its `state` is `active`.

## IDs

Read network and asset IDs from `listNetworks` and `listAssets`. A network's `id` is the `network_id` everywhere else, and an asset's `id` is its `asset_id`.

An asset belongs to one network, and its `asset_key` is unique only there: every native asset's key is `native`. `createWithdrawal` takes no `network_id`, because the `asset_id` names the network.

## Amounts

| Where | Form |
|---|---|
| Requests | A positive decimal string. JSON numbers, signs and exponents are refused. |
| Responses | A decimal string with no exponent and no trailing zeros |
| `amounts` in payments and `transaction.*` events | Signed: negative is money leaving the install |
| `amounts` in `withdrawal.*` events | The payout's asset and positive amount |

`"0.5"` of ETH is half an ether, not a count of wei. An `amount` finer than the asset allows gets `422` with `invalid_amount_precision`.

Parse amounts with a decimal type, never a float, and compare them as numbers, not strings.
