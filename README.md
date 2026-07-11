# fiatless
OpenSource crypto payment gateway


# Setting up

You are responsible for generating and storing securely seed phrases for your wallet. For example, you can generate BIP-0039 seed phrase using next command:

```
docker run --rm python:3-alpine sh -c "pip install mnemonic && python -c 'from mnemonic import Mnemonic; print(Mnemonic(\"english\").generate())'"
```

Then you need to set seed phrase in environment variable:


```
docker run -d --name fiatless \
  -p 8000:8000 \
  --restart always \
  -e TRON_WALLET_SEED_PHRASE="your-seed-phrase-here" \
  devforth/fiatless:latest
```

Same in compose:

```
version: '3.8'

services:
  fiatless:
    image: devforth/fiatless:latest
    container_name: fiatless
    restart: always
    environment:
      TRON_WALLET_SEED_PHRASE: "your-seed-phrase-here"
    ports:
      - "8000:8000"
```

## Supported env variables


| Environment Variable                | Blockchain  | Acceptable Values                       | Example                               | Default Value           |
|-------------------------------------|------------|------------------------------------------|---------------------------------------|-------------------------|
| `MODE`                              | All        | `mainnet`, `testnet`                     | `mainnet`                            | `testnet`               |
| `BITCOIN_WALLET_SEED_PHRASE`        | Bitcoin    | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `BINANCE_WALLET_SEED_PHRASE`        | Binance    | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `SOLANA_WALLET_SEED_PHRASE`         | Solana     | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `ETHEREUM_WALLET_SEED_PHRASE`       | Ethereum   | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `TRON_WALLET_SEED_PHRASE`           | Tron       | (Any BIP-0039 seed phrase)               | `word1 word2 ... word12`             | _(None, must be set)_   |
| `TRON_NODE_ADDRESS`                 | Tron       | (Any Tron gRPC endpoint)                 | `grpc.trongrid.io:50051`             | _MODE-aware: `grpc.trongrid.io:50051` (mainnet) / `grpc.nile.trongrid.io:50051` (testnet)_ |
| `TRON_API_KEY`                      | Tron       | (Any valid TronGrid API key)             | `your-trongrid-api-key`              | _(None; required by TronGrid)_ |


## Wallet history sync

Beside the RPC block scanners, each chain can additionally sync wallet history
from a public indexer / history API (`internal/walletsync`). This reconciles
and backfills the `transactions` ledger and — crucially — downloads history for
a wallet the moment it is created (`POST /create-wallet` schedules a one-time
backfill) instead of rescanning old blocks. The scanners keep running; sync is
purely additive and `transactions` stays the balance source of truth (its
`(tx_id, token_id, to_address, amount)` unique index absorbs any overlap).

Sync is off by default per chain family; enable it with the flag, and supply
the provider's API key via env only (keys are never stored in the DB, logs, or
AdminForth). Progress is visible read-only under AdminForth → Wallet Sync.

### EVM (Ethereum, BSC, dynamic chains) — Etherscan V2

| Environment Variable | Acceptable Values | Default |
|---|---|---|
| `EVM_WALLET_SYNC_ENABLED` | `true`, `false` | `false` |
| `ETHERSCAN_API_KEY` | (Etherscan V2 multichain key) | _(none)_ |
| `ETHERSCAN_BASE_URL` | (V2 API base URL) | `https://api.etherscan.io/v2/api` |
| `ETHERSCAN_RPS` | requests/sec | `2` |
| `ETHERSCAN_PAGE_SIZE` | rows per page | `100` |
| `ETHERSCAN_MAX_PAGES_PER_RUN` | pages per stream per run | `5` |
| `EVM_WALLET_SYNC_CONFIRMATIONS` | block safety lag | `12` |

Built-in Ethereum/BSC use these directly. Dynamic EVM chains must additionally
opt in through their `blockchains.meta.indexer` block
(`{"enabled":true,"provider":"etherscan_v2"}`, optionally overriding
`base_url`, `api_key_env`, `confirmations`) — availability is never inferred
from `chains.json` explorers. A chain id Etherscan V2 does not serve records a
cursor error and leaves the RPC scanner untouched.

### Tron — Tronscan

| Environment Variable | Acceptable Values | Default |
|---|---|---|
| `TRON_WALLET_SYNC_ENABLED` | `true`, `false` | `false` |
| `TRONSCAN_BASE_URL` | (Tronscan API base URL) | _MODE-aware: `https://apilist.tronscanapi.com` (mainnet) / `https://nileapi.tronscan.org` (Nile testnet)_ |
| `TRONSCAN_API_KEY` | (TronScan `TRON-PRO-API-KEY`) | _(none)_ |
| `TRONSCAN_RPS` | requests/sec | `5` |
| `TRONSCAN_PAGE_SIZE` | rows per page | `50` |
| `TRONSCAN_MAX_PAGES_PER_RUN` | pages per stream per run | `5` |
| `TRONSCAN_OVERLAP_MS` | timestamp re-scan overlap (ms) | `300000` |

Covers native TRX and TRC20 transfers — the latter being history the RPC block
scanner does not parse today.

### Roadmap

Just an example of env var extending.

#### Custom blockchains


| Environment Variable                | Blockchain  | Acceptable Values                       | Example                               | Default Value           |
|-------------------------------------|------------|------------------------------------------|---------------------------------------|-------------------------|
| `TRON_NODE`                         | Tron       | `TRONGRID` | `CUSTOM`                    | `TRONGRID`                           | `TRONGRID`               |
| `TRON_CUSTOM_RPC_URL`               | Tron       | (Any valid RPC URL)                      | `TRONGRID`                           |  _(None, must be set)_              |
| `TRON_CUSTOM_API_KEY`               | Tron       | (Any valid API key)                      | `123141541`                          |  _(None, must be set)_               |
| `TRON_CUSTOM_API_KEY_HEADER`        | Tron       | (Any valid header name)                   | `Authorization`                      |  _(None, must be set)_              |


### QuickNode

| Environment Variable                | Blockchain  | Acceptable Values                       | Example                               | Default Value           |
|-------------------------------------|------------|------------------------------------------|---------------------------------------|-------------------------|
| `TRON_NODE`                         | Tron       | `TRONGRID` | `QUICKNODE`                    | `QUICKNODE`                           | `TRONGRID`               |
| `TRON_QUICKNODE_API_KEY`            | Tron       | (Any valid QUICKNODE API key)                      | `123141541`                     |  _(None, must be set)_               |


