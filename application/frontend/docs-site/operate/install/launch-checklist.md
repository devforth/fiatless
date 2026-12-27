---
title: "Launch checklist"
---

# Launch checklist

The first start of an install that takes real money, step by step. It brings up Tron (TRX, USDT), Ethereum (ETH, USDT,
USDC) and BSC (BNB, USDT, USDC). Run it on testnet first ([Testnet](testnet.md)): the code is the same.

Before real customers, also run your own funded deposits, payouts and sweeps on every network, test a restore and a
rollback, and start with a small amount.

## 1. Nodes {#nodes}

A node decides what is credited and paid ([What Fiatless believes](../connect/nodes.md#trust-model)). Run your own where
you can, or use a reputable provider's paid plan over `https://`. Never use a free public endpoint.

- **Tron** ([Tron](../connect/tron.md)): `vm.supportConstant` and `vm.saveInternalTx` are `true` on the node, and
  `TRON_NODE_TLS=true` for a public host. A free TronGrid account reads mainnet only cheaply.
- **BSC** ([EVM nodes](../connect/evm-nodes.md)): an archive node, or a plan that traces old blocks, at 25 requests a
  second.
- **Ethereum** ([EVM nodes](../connect/evm-nodes.md)): a full node or plan with traces and receipts.

Start leaves out a network whose node serves another chain or does not answer, and `/readyz` names it.

## 2. Seeds and keys {#seeds-and-keys}

- **Generate a fresh seed for each network, offline** ([Custody](../security/custody.md#make-a-seed)):
  `TRON_WALLET_MNEMONIC`, `ETHEREUM_WALLET_MNEMONIC` and `BSC_WALLET_MNEMONIC`. Never reuse a seed, from a test or from an
  earlier install: the new database would hand out its old addresses again, to new customers.
- **Write it as lower-case words with single spaces.** A seed in any other spelling, or a published test phrase, leaves
  its network out, and `/readyz` names the setting.
- **Deliver seeds from your secret store,** as files or in the settings file
  ([Where they go](../connect/secrets.md#where-they-go)). Never put one in a tracked file or on a command line. The api
  holds them: whoever reaches its host can take every deposit and treasury on those networks.
- **Make each API key fresh** and store only its digest ([API keys](../run/access.md#api-keys)). Give one key
  `admin:metrics` alone, to read `/readyz` and the metrics.
- **On the production composition, generate `WEBHOOK_SIGNING_KEY` once** and keep it: a new one breaks every receiver's
  signature check.

At every start the api logs one warning per seed it holds, and the console shows **Seeds on server**. That is normal.

## 3. Depths and money lanes {#depths-and-money-lanes}

Add these to the api's settings, with the seeds and nodes. The two switches turn payouts on; sweeps need no setting:

```sh
BSC_RPS=25
TRON_OUTBOUND_ENABLED=true
EVM_OUTBOUND_ENABLED=true
```

Tron sweeps also need Tronscan: set `TRONSCAN_BASE_URL` to `https://apilist.tronscanapi.com` and `TRONSCAN_API_KEY` to
your key ([Tronscan](../connect/tron.md#tronscan)).

Replace every `REPLACE-WITH-OPERATOR`, and empty the settings of the networks you do not run: nothing starts while one is
left.

A deposit is credited, and a payout settled, at the network's confirmation count:

| Network | Default | Why |
| --- | --- | --- |
| Tron | 25 | Tron makes a block final about 19 deep |
| Ethereum | 64 | Ethereum makes a block final after about 13 minutes |
| BSC | 12 | BSC makes a block final 3 deep; 12 is about 5 seconds |

Below these finality depths (Ethereum 64, BSC 3, Tron 19) a chain reorganization can take back a credited deposit. You
change the count, and the limits on network fees, on the network's page.

## 4. Treasuries {#bind-treasuries}

Each network's treasury is its seed's first address. The first start binds it, and that network's funds live there from
then on.

1. **Deploy** as [Deploy](deploy.md) says.
2. **Check each treasury before you fund it.** On an offline machine, derive the address from each seed with two
   independent tools:

   | Network | Path |
   | --- | --- |
   | Tron | `m/44'/195'/0'/0/0` |
   | Ethereum, BSC | `m/44'/60'/0'/0/0` |

   With two people present, compare it character by character with the treasury the console shows on **Receive**. If they
   differ, send nothing: correct the seed or passphrase, start again on a new database, and check again
   ([Check a treasury](../security/custody.md#check-a-treasury)).
3. **Fund each treasury.** Include the network's own coin: it pays the fees.

A later start on another seed or passphrase halts that network: it still credits deposits, and issues no address, pays
nothing and sweeps nothing. `/readyz` names it in `money_lanes`, and its page shows a red banner. Restore the right seed
and apply the change ([Treasury binding](../security/custody.md#treasury-binding)).

## 5. Tokens {#list-tokens}

TRX, ETH and BNB come with their networks. On each network's page press **Add token**, then **Enable** in its Assets
panel ([Tokens](../run/tokens.md)). Check each contract against the issuer's own page first: it can never be changed.

| Network | Token | Standard | Contract | Decimals | Coin |
| --- | --- | --- | --- | --- | --- |
| Tron | USDT | `tron_trc20` | `TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t` | 6 | `usdt` |
| Ethereum | USDT | `evm_erc20` | `0xdAC17F958D2ee523a2206206994597C13D831ec7` | 6 | `usdt` |
| Ethereum | USDC | `evm_erc20` | `0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48` | 6 | `usdc` |
| BSC | USDT | `evm_erc20` | `0x55d398326f99059fF775485246999027B3197955` | 18 | `usdt` |
| BSC | USDC | `evm_erc20` | `0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d` | 18 | `usdc` |

No restart is needed.

## 6. Sweeps {#sweep-policies}

TRX, ETH, BNB, USDT and USDC start with a sweep policy, and an asset is swept while its network's **Auto sweep** is on.
Read each policy on the network's page and change what does not suit you
([Sweep policies](../run/money-lanes.md#sweep-policies)). Amounts are in whole coins: 0.05 on ETH is 0.05 ETH.

## 7. Acceptance {#acceptance}

Count the treasuries once you have funded them: on the Ethereum and BSC pages, and on Tron's if it offers it, press
**Count…** or **Start counting…** beside each treasury asset. Later top-ups count by themselves.

Before you take traffic, all of these must hold:

- `/readyz`, read with the `admin:metrics` key, answers `ready`, and its `chains` check names no network.
- Its `money_lanes` check begins `enabled: EVM (Ethereum/BSC), Tron` and names no network as sweeping nothing or as
  halted. `no chain is enabled` is not acceptance.
- `GET /api/v1/networks` lists `tron`, `ethereum` and `bsc`, each with `testnet` false.
- `GET /api/v1/assets` lists the five tokens with deposits and payouts on.
- On Tron's page in the console, **Details**, then **Technical**, shows its treasury history as **Complete**. While a
  read keeps failing it says **Retrying**, and why.
- From outside your network only your TLS terminator answers ([From outside](../connect/tls-proxy.md#from-outside)).
- The database roles have no extra rights ([Roles](../connect/database.md#roles)).
- No account on the host uses the image's uids ([The host's uids](deploy.md#host-uids)).

Keep a record: the image digest, who checked each treasury and contract, the `/readyz` answer, and who approved going
live.

## Decisions before you take traffic {#decisions}

- **Payout approval and limits.** A payout past a limit waits for a person. Set the mode and the limits on **Payout
  approval** ([Payout approval](../run/money-lanes.md#payout-approval)). Keep in each treasury only what you are prepared
  to see paid out.
- **A rate limit.** The API has none: set one in your proxy.
- **Small deposits.** Every payment is credited and announced, however small. Decide in your own system what the smallest
  payment you act on is.
- **Where it runs.** Real money runs the production composition with your own PostgreSQL, or the one image on a host nobody
  else uses ([Overview](../index.md#real-money)).
- **Backups.** Use point-in-time recovery and test a restore. After a restore from a plain dump, payouts made since could
  be paid again ([Backups](../run/backups-and-recovery.md)).
- **Bitcoin, XRPL and Solana.** They have passed on their test networks only: run your own funded cycles on mainnet first.
  On Bitcoin keep Auto sweep on, since payouts spend only the treasury that sweeps fill.
- **Upgrades.** Read each release's notes, and keep the backup from before the upgrade until you accept the new release.
