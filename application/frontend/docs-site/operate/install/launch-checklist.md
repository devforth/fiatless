---
title: "Launch checklist"
external: [NAME_FILE]
---

# Launch checklist

The first start of an install that takes real money, one step at a time, with a check after each. It brings up the
networks most installs start with: Tron (TRX, USDT), Ethereum (ETH, USDT, USDC) and BSC (BNB, USDT, USDC), each with
deposits, payouts and sweeping. Bitcoin, XRPL and Solana pay out and sweep the same way; their settings stay unset
here, and [Decisions](#decisions) says what to weigh before you add them.

On a new database, sections 1 to 7 in order bring the three networks up. Each item says what to set, what checks it,
and what happens if it is missed. Run it on testnet first ([Testnet](testnet.md)): the code is the same. Read
`/readyz` with a key that holds `admin:metrics` ([Reading a start](deploy.md#reading-a-start)): without one its checks
name no network, setting or lane.

Nothing here replaces your own release gates, each recorded with its date, environment, person, reviewer and result:

- funded deposit, confirmation, payout, sweep and reorg cycles for every network and asset;
- soak, provider failover, restart and load tests;
- seed custody: backup, recovery, access control and what to do if a seed leaks
  ([Custody](../security/custody.md));
- reviewed release artifacts, and kept SBOMs, image digests, signatures and provenance
  ([Build the images](build-images.md));
- backups with point-in-time recovery and a measured restore test ([Backups](../run/backups-and-recovery.md));
- a small first amount of real money, a rehearsed rollback ([Deploy](deploy.md#application-rollback)) and two people
  for each step that moves money.

## 1. Nodes {#nodes}

Every node must serve the network its setting names. Start proves it (the EVM chain id, the Tron genesis) and leaves a
network on the wrong node out, named in `/readyz`. Fiatless believes what its nodes say, so a node decides what is
credited and paid ([What Fiatless believes](../connect/nodes.md#trust-model)). Run your own where you can, or a
reputable provider's paid plan over TLS, never a free public endpoint. The Connect pages say what each family's node
needs, which plans serve it and how to check it.

**Tron** (`TRON_NODE_ADDRESS`, `TRON_NODE_TLS=true`, [Tron](../connect/tron.md)):

- `vm.supportConstant = true`, or every fee estimate and token read fails; start asks the node and leaves Tron out
  when it reports false.
- `vm.saveInternalTx = true` before the node processes the blocks you will scan, or TRX a contract sends a customer is
  never credited; no API reports this flag, so confirm it in the node's `config.conf`.
- `storage.balance.history.lookup = true` for TRX custody bound to a solidified block.
- TLS on mainnet; mainnet TronGrid meters credits, and a new free account cannot follow mainnet
  ([TronGrid credits](../connect/tron.md#trongrid-credits)).
- `TRON_CANONICAL_MAX_REORG_DEPTH` stays at most 64.

**BSC** (`BSC_NODE_URL`, `BSC_RPS`, [EVM nodes](../connect/evm-nodes.md)):

- an archive node, or a plan that traces blocks as old as the longest outage you accept: a full node keeps under a
  minute of BSC's state;
- a trace method, `debug_traceBlockByNumber` with `callTracer` or `trace_block`; a node with neither commits no block
  with transactions;
- 20 requests a second or more, and each call on a full block well under 0.7 seconds
  ([Rate and latency](../connect/evm-nodes.md#rate-and-latency));
- `https://` on mainnet.

**Ethereum** (`ETHEREUM_NODE_URL`, `ETHEREUM_RPS`): a trace method and receipts, `https://`, and state at the
confirmed block: at the 64-block depth of section 3 a full node survives a scanner outage of about 12 minutes; an
archive node has no such bound.

**Resolvers.** Run your own DNS resolvers, or point every node setting at a host you control: a DNS blocklist that
answers a node's name with a sinkhole leaves that network out, and only `/readyz` says so
([Your own resolvers](../connect/nodes.md#resolvers)). Alert on `ReplicaNotReady` so a network left out pages someone.

## 2. Seeds and keys {#seeds-and-keys}

**One seed per network.** `TRON_WALLET_MNEMONIC`, `ETHEREUM_WALLET_MNEMONIC` and `BSC_WALLET_MNEMONIC`, each with its
optional `*_WALLET_PASSPHRASE`, reach the api from your secret store: in the settings file you pass with `--env-file`,
or in a file its `NAME_FILE` setting names, never in a tracked file and never with `-e` on a command line. The api holds
them: anyone with access to its host or its environment can take every deposit and treasury balance on those networks.

**Generate each seed fresh and offline,** for this install alone ([Custody](../security/custody.md)). Never reuse a
test, development or demo-stack seed, nor rebuild an install from an earlier one's: a new database issues the seed's
first addresses again, and each address's earlier payments are read and announced to merchants as payments to the new
customer. Store it as its lower-case words separated by single spaces, with nothing around them, and write any
passphrase in printable ASCII. Every network refuses a seed in any other spelling, a published test phrase whatever
its passphrase, and a passphrase that is not in Unicode NFKD form, has anything around it, or holds a character the
rule refuses, and leaves that network out with `/readyz` naming the setting.

**One warning per seed.** At every start the api logs one `WARN` per network whose seed it holds, and the console
shows a **Seeds on server** pill beside its mode badge. That is the custody this release runs on, not a fault.

**Each treasury is its seed's first address,** index 0: `m/44'/195'/0'/0/0` on Tron, `m/44'/60'/0'/0/0` on Ethereum
and BSC. The first start binds it (section 4), and payouts draw on it.

**Keys.**

- Mint every API key fresh and store only its digest in `API_AUTH_KEYS_JSON` ([API keys](../run/access.md#api-keys)).
  Never reuse the demo stack's key: the release contract refuses it on every production surface. One key holds
  `admin:metrics` alone, for the scraper and for reading `/readyz` ([Monitoring](../connect/monitoring.md#metrics-key)).
- `WEBHOOK_SIGNING_KEY`: every webhook endpoint's secret derives from it, so changing it breaks every receiver's
  signature check at once. The one image generates it on its first start and keeps it on its volume; under the
  production composition generate it once (`openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n'`), and every
  command and the api refuse to start without it.
- Everything else secret comes from your secret store ([Secrets](configuration.md#secrets)): written bare in the one
  image's settings file, single-quoted in the production composition's
  ([Where settings live](configuration.md#where-settings-live)).

## 3. Depths and money lanes {#depths-and-money-lanes}

Add these to the api's settings, with the seeds:

```sh
BSC_RPS=25
TRON_OUTBOUND_ENABLED=true
EVM_OUTBOUND_ENABLED=true
```

`BSC_RPS=25` is the node rate section 1 asks for BSC. Unset, it is 10: the scanner then reads about 3 blocks a second
against the chain's 2.2, so it catches up from an outage slowly, and BSC payouts wait meanwhile. The two switches turn
payouts on; sweeping takes no setting ([Payouts and sweeps](../run/money-lanes.md#switches)).

A network credits a deposit, and settles a payout, at its confirmation depth. At its first start (section 4) each
network writes its runtime identity, its native coin (TRX, ETH, BNB), its first list of assets and its confirmation
policy at its default depth:

| Network | Default | Setting | Why |
| --- | --- | --- | --- |
| Tron | 25 | `TRON_CANONICAL_CONFIRMATIONS` | Tron solidifies a block about 19 deep; 25 leaves margin |
| Ethereum | 64 | `ETHEREUM_CANONICAL_CONFIRMATIONS` | Ethereum finalizes a block about two epochs (64 slots) after it, about 13 minutes |
| BSC | 12 | `BSC_CANONICAL_CONFIRMATIONS` | fast finality makes a block final once its child is justified, 3 deep; 12, about 5 seconds, leaves margin |

To start a network at another depth, set its setting before its first start, in plain decimal digits from 1 to 1000
(10000 on Tron). After the first start the stored policy governs; a running network's depth changes on its page, with
a reason, audited ([Confirmation depths](../run/confirmation-depths.md)). Below a chain's finality (Ethereum 64, BSC 3,
Tron 19) a reorg can take back a deposit that was already credited.

EVM payouts and sweeps spend within each network's fee limits: Ethereum starts at 200,000 gas, 50 gwei and 0.005 ETH a
payout, BSC at 200,000 gas, 5 gwei and 0.001 BNB. Review them on each network's page (**Fee limits**) and change them
there; a change applies at the next start ([Payout fee policies](../run/money-lanes.md#payout-policies)).

Tron sweeping needs the Tron treasury's history, which the api reads from Tronscan. Set `TRONSCAN_BASE_URL` to
`https://apilist.tronscanapi.com`, Tronscan's own API, or to your own Tronscan-compatible endpoint, and
`TRONSCAN_API_KEY` to your key. While Tronscan fails, Tron deposits are credited but not swept, the wallets wait
spending none of their history attempts, and each reads again once Tronscan answers
([Tronscan](../connect/tron.md#tronscan)). The api reads both settings only at start: correct a wrong one, recreate the
api ([Applying a change](configuration.md#apply-a-change)), then run `fiatless-cli history-resume` for each wallet
`fiatless-cli history` lists as failed.

No process starts, on any network, while a setting still holds `production.env.reference`'s `REPLACE-WITH-OPERATOR`
placeholder; the refusal names each one ([Placeholders](configuration.md#placeholders)). Replace every placeholder this
checklist uses (`DATABASE_HOST`, `ETHEREUM_NODE_URL`, `BSC_NODE_URL`, `TRON_NODE_ADDRESS`, `TRONSCAN_BASE_URL`) and
empty the rest: `BITCOIN_NODE_URL`, `BITCOIN_HISTORY_INDEX_URL`, `SOLANA_NODE_URL` and `XRPL_NODE_URL`. Node, index and
explorer URLs are `https://`; plain `http://` is accepted only to a literal loopback or private address. No client
follows a redirect, so set the URL the server answers at itself.

## 4. Treasuries {#bind-treasuries}

1. **Deploy** as [Deploy](deploy.md) says. On a new database this first start writes the network catalog, binds each
   network's treasury, the index-0 address its seed and passphrase derive, and starts Tron, Ethereum and BSC with what
   section 3 lists. A binding says where that network's funds live from then on, so check each one before anything is
   sent to it.
2. **Check each treasury before you fund it.** On an offline machine, derive each seed's index-0 address with two
   independent tools and compare them character by character:

   | Network | Path your tools derive |
   | --- | --- |
   | Tron | `m/44'/195'/0'/0/0` |
   | Ethereum | `m/44'/60'/0'/0/0` |
   | BSC | `m/44'/60'/0'/0/0` |

   Then, with two people present, compare that address character by character with the treasury the console shows for
   the network on **Receive**: on Ethereum and BSC in its EIP-55 mixed case,
   on Tron in Base58. When they match, that treasury may be funded. When they differ, the api holds another seed or
   passphrase than the one you reviewed, and the first start bound a treasury that is not your backup's. Send nothing
   to it: correct the secret, start again on a new database, and check again
   ([Check a treasury before you fund it](../security/custody.md#check-a-treasury)).
3. **A later start on another seed halts that network.** A seed or passphrase that derives another treasury than the
   bound one halts that network alone: it keeps crediting the addresses it handed out, and issues no new one, pays
   nothing and sweeps nothing, while every other network runs. `/readyz` stays `ready`; its `money_lanes` check names
   the network, the bound treasury and the one the seed derives, and the network's page shows a red banner. Restore
   the seed and passphrase that derive the bound treasury and recreate the api, or start the network over with the
   current seed ([A start on another seed halts the network](../security/custody.md#a-start-on-another-seed-halts-the-network)).
   A seed that is not a valid phrase is refused before anything is derived, naming its setting, and leaves its network
   out. Neither shows a word of the seed.

`/readyz`'s `chains` check names any network left out, with why: a confirmation depth misspelled or out of range; a
seed that is no valid phrase; a node on another network or out of reach, each named by its setting (`the node at
BSC_NODE_URL failed its chain id check: EVM RPC chain ID 1 differs from configured 56`). Fix each and recreate the api;
left alone, the api composes it again within five minutes and restarts itself.

## 5. Tokens {#list-tokens}

TRX, ETH and BNB came with their networks in section 4. List each token from the console: **Add token**, then
**Enable** in the Assets panel of its network's page, as [Tokens](../run/tokens.md) says.

| Network | Token | Standard | Contract | Decimals | Coin |
| --- | --- | --- | --- | --- | --- |
| Tron | USDT | `tron_trc20` | `TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t` | 6 | `usdt` |
| Ethereum | USDT | `evm_erc20` | `0xdAC17F958D2ee523a2206206994597C13D831ec7` | 6 | `usdt` |
| Ethereum | USDC | `evm_erc20` | `0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48` | 6 | `usdc` |
| BSC | USDT | `evm_erc20` | `0x55d398326f99059fF775485246999027B3197955` | 18 | `usdt` |
| BSC | USDC | `evm_erc20` | `0x8AC76a51cc950d9822D68b83fE1Ad97B32Cd580d` | 18 | `usdc` |

The console reads the contract's decimals and lists nothing when they differ or the contract cannot be read, so a
wrong number cannot become permanent. The contract address is still yours to verify against the issuer before you add
it: it is the asset's identity forever. Once you have verified the token, enable it with the capabilities you mean.

No restart: the running scanner takes each listing on its next tick. A capability left off is turned on later with
the token's Deposits or Payouts switch in the same panel, which records you and your reason in the Audit log. Until
then a merchant's payout of it answers 422 `asset_unavailable`.

## 6. Sweeps {#sweep-policies}

An asset is swept into its treasury once it has a sweep policy and its network's **Auto sweep** is on (the network's
page). TRX, ETH, BNB, USDT and USDC start with a default policy sized against their sweep's worst fee
([the defaults](../run/money-lanes.md#sweep-policies)); read each on the network's page and set your own where it does
not suit you, the native coin's first, since it pays the token transfers' fees. The planner reads a policy at its next
pass, with no restart. The minimum and the amount left behind are in whole units of the asset: 0.05 on ETH is 0.05
ETH, and 10 on USDT is 10 USDT.

A customer address is swept once its history is certified: on Ethereum and BSC from the network's own node, on Tron
through its history lane. Switching an asset's policy off on the network's page stops it from the planner's next
pass; a native coin's is refused while a token of its network is swept.

## 7. Acceptance {#acceptance}

Count the Ethereum and BSC treasuries once you have funded them. Their history cannot be proven, so their balances
count only from a first Count: on the network's page press **Count…** beside each treasury asset whose funding shows as
not counted, or **Start counting…** where nothing is uncounted. A Count asks you to type the amount back and a reason,
and is audited. After it, top-ups count by themselves. If the Tron page offers either button, count there too.

Before you take traffic, all of these must hold:

- `/readyz`, read with the `admin:metrics` key, answers `ready`, and its `chains` check names no network.
- Its `money_lanes` check begins `enabled: EVM (Ethereum/BSC), Tron` and names no network after
  `sweeping nothing on these networks`: a network whose sweep lane could not start is named there with why, while the
  check stays `ok`; fix each and recreate the api. A first start that composed nothing also answers `ready`, saying
  `no chain is enabled` there: that is not acceptance. Nor is a network it names as
  `halted by a treasury binding this seed does not derive` (section 4).
- `GET /api/v1/networks` lists TRON, Ethereum and BNB Smart Chain (codes `tron`, `ethereum` and `bsc`), each with
  `testnet` false and with the `confirmations.required` section 3 lists.
- `GET /api/v1/assets` lists the five tokens with deposits and payouts on.
- The Ethereum and BSC pages offer neither **Count…** nor **Start counting…** beside a treasury asset.
- `fiatless-cli history` shows Tron with `RETRYING` 0 and `FAILED` 0 once the treasury's first walk has run.
- From outside your network, nothing but your TLS terminator answers on the host's own addresses
  ([From outside](../connect/tls-proxy.md#from-outside)).
- On your own database, the three roles are ordinary ones: no flag set and a member of no role
  ([Roles and grants](../connect/database.md#roles)).
- No account or service on the host holds uid 1000, 1001 or 70, or Docker's user namespace remapping is on
  ([The host's uids](deploy.md#host-uids)).

Keep, without credentials or seed material: the image digest and the release contract's output; each treasury's
derivation check and who checked it; each token's contract check; the `/readyz` answer above; the funded cycles of your
release gates; and who approved going live, when.

## Decisions before you take traffic {#decisions}

Fiatless leaves these to you. Decide each before real money arrives.

- **Payout approval and limits.** By default a payout past any of the install's limits waits for a person to approve
  it. USDT and USDC count as 1 USD; a payout of another coin with no fresh price waits too. Set the mode and the
  limits on **Payout approval** ([Payout approval](../run/money-lanes.md#payout-approval)). Keep in each treasury only
  what you are prepared to see paid out.
- **A rate limit.** The API limits no request rate of its own. Decide the limits per key and per address and enforce
  them in front of it, at the TLS terminator or a proxy.
- **Dust at addresses that did not ask for it.** Every arrival of a listed asset at an address that did not request it
  opens an `UnrequestedArrivalsOpen` case until a person decides it, with no minimum below which none opens: Tron
  address-poisoning dust opens one per poisoned address.
- **Seeds held in the process.** The api holds each network's seed (section 2); no external signer (MPC, an HSM or a
  signing service) is supported yet. Keep the host and its secrets to the people who may move these funds.
- **Where it runs.** Real money runs the production composition with your own PostgreSQL, or the one image on a host
  nobody else uses ([Overview](../index.md#real-money)).
- **Backups.** Fiatless ships no backup tooling, and a dump alone loses everything since it was taken: payouts made
  after it would be paid again, and addresses issued after it handed out again. Run the database with point-in-time
  recovery and test a restore on a schedule ([Backups](../run/backups-and-recovery.md)).
- **Bitcoin, XRPL and Solana.** They pay out and sweep the same way, and have passed acceptance on their test
  networks: run your own funded cycles on mainnet before you hold real funds there. On Bitcoin, Auto sweep stays on
  while payouts run, since payouts spend only the treasury its consolidation fills.
- **Upgrades.** Read each release's notes before you deploy it ([Releases](../run/releases.md)), and keep the
  pre-upgrade dump until the new release is accepted ([Upgrades](deploy.md#upgrades)).
