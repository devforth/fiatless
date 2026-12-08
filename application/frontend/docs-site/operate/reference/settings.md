---
title: "Settings"
---

# Settings

Every setting in [production.env.reference](/operate/downloads/production.env.reference), by section, with the value the api takes when a setting is unset. The template says what each one does.

## Deployment inputs

| Setting | Api default | In the template |
|---|---|---|
| <span id="fiatless_api_image"></span>`FIATLESS_API_IMAGE` |  |  |
| <span id="fiatless_admin_image"></span>`FIATLESS_ADMIN_IMAGE` |  |  |
| <span id="fiatless_api_env_file"></span>`FIATLESS_API_ENV_FILE` |  |  |
| <span id="fiatless_admin_env_file"></span>`FIATLESS_ADMIN_ENV_FILE` |  |  |
| <span id="fiatless_api_secrets_dir"></span>`FIATLESS_API_SECRETS_DIR` |  |  |
| <span id="fiatless_admin_secrets_dir"></span>`FIATLESS_ADMIN_SECRETS_DIR` |  |  |
| <span id="fiatless_migrate_secrets_dir"></span>`FIATLESS_MIGRATE_SECRETS_DIR` |  |  |
| <span id="fiatless_api_port"></span>`FIATLESS_API_PORT` |  |  |
| <span id="fiatless_admin_port"></span>`FIATLESS_ADMIN_PORT` |  |  |
| <span id="adminforth_client_ip_header"></span>`ADMINFORTH_CLIENT_IP_HEADER` |  |  |
| <span id="console_csp_report_only"></span>`CONSOLE_CSP_REPORT_ONLY` |  | `0` |
| <span id="fiatless_migration_database_url"></span>`FIATLESS_MIGRATION_DATABASE_URL` |  |  |

## API runtime environment

| Setting | Api default | In the template |
|---|---|---|
| <span id="mode"></span>`MODE` | `testnet` | `mainnet` |
| <span id="port"></span>`PORT` | `8080` | `8080` |
| <span id="database_host"></span>`DATABASE_HOST` | `localhost` | `REPLACE-WITH-OPERATOR-DATABASE-HOST` |
| <span id="database_port"></span>`DATABASE_PORT` | `5432` | `5432` |
| <span id="database_user"></span>`DATABASE_USER` | `fiatless_runtime` | `fiatless_runtime` |
| <span id="database_name"></span>`DATABASE_NAME` | `fiatless` | `fiatless` |
| <span id="database_sslmode"></span>`DATABASE_SSLMODE` | `verify-full` | `verify-full` |
| <span id="database_sslrootcert"></span>`DATABASE_SSLROOTCERT` |  |  |
| <span id="database_password"></span>`DATABASE_PASSWORD` |  |  |
| <span id="database_dsn"></span>`DATABASE_DSN` |  |  |
| <span id="api_auth_keys_json"></span>`API_AUTH_KEYS_JSON` |  |  |
| <span id="rates_enabled"></span>`RATES_ENABLED` | `false` | `false` |
| <span id="rates_max_age"></span>`RATES_MAX_AGE` | `5m0s` | `5m` |
| <span id="rates_max_deviation_bps"></span>`RATES_MAX_DEVIATION_BPS` | `200` | `200` |
| <span id="webhook_signing_key"></span>`WEBHOOK_SIGNING_KEY` |  |  |
| <span id="ethereum_node_url"></span>`ETHEREUM_NODE_URL` |  | `https://REPLACE-WITH-OPERATOR-ETHEREUM-RPC` |
| <span id="bsc_node_url"></span>`BSC_NODE_URL` |  | `https://REPLACE-WITH-OPERATOR-BSC-RPC` |
| <span id="bitcoin_node_url"></span>`BITCOIN_NODE_URL` |  | `https://REPLACE-WITH-OPERATOR-BITCOIN-RPC` |
| <span id="solana_node_url"></span>`SOLANA_NODE_URL` |  | `https://REPLACE-WITH-OPERATOR-SOLANA-RPC` |
| <span id="xrpl_node_url"></span>`XRPL_NODE_URL` |  | `https://REPLACE-WITH-OPERATOR-XRPL-RPC` |
| <span id="ethereum_rps"></span>`ETHEREUM_RPS` | `10` | `10` |
| <span id="bsc_rps"></span>`BSC_RPS` | `10` | `25` |
| <span id="tron_rps"></span>`TRON_RPS` | `10` | `10` |
| <span id="tron_node_address"></span>`TRON_NODE_ADDRESS` |  | `REPLACE-WITH-OPERATOR-TRON-GRPC-HOST:443` |
| <span id="tron_node_tls"></span>`TRON_NODE_TLS` |  | `true` |
| <span id="tron_api_key_header"></span>`TRON_API_KEY_HEADER` | `TRON-PRO-API-KEY` | `TRON-PRO-API-KEY` |
| <span id="tron_solidity_node_address"></span>`TRON_SOLIDITY_NODE_ADDRESS` |  |  |
| <span id="tron_node_http_url"></span>`TRON_NODE_HTTP_URL` |  |  |
| <span id="tron_canonical_max_reorg_depth"></span>`TRON_CANONICAL_MAX_REORG_DEPTH` | `64` | `64` |
| <span id="tron_canonical_pass_unreadable"></span>`TRON_CANONICAL_PASS_UNREADABLE` |  |  |
| <span id="solana_canonical_pass_unreadable"></span>`SOLANA_CANONICAL_PASS_UNREADABLE` |  |  |
| <span id="tronscan_base_url"></span>`TRONSCAN_BASE_URL` |  | `https://REPLACE-WITH-OPERATOR-TRONSCAN-COMPATIBLE-ENDPOINT` |
| <span id="tronscan_api_key"></span>`TRONSCAN_API_KEY` |  |  |
| <span id="tron_api_key"></span>`TRON_API_KEY` |  |  |
| <span id="bitcoin_node_user"></span>`BITCOIN_NODE_USER` |  |  |
| <span id="bitcoin_node_password"></span>`BITCOIN_NODE_PASSWORD` |  |  |
| <span id="bitcoin_history_index_url"></span>`BITCOIN_HISTORY_INDEX_URL` |  | `https://REPLACE-WITH-OPERATOR-ESPLORA-COMPATIBLE-ENDPOINT` |
| <span id="ethereum_canonical_confirmations"></span>`ETHEREUM_CANONICAL_CONFIRMATIONS` | `64` | `64` |
| <span id="bsc_canonical_confirmations"></span>`BSC_CANONICAL_CONFIRMATIONS` | `12` | `12` |
| <span id="evm_dynamic_signer_profiles_json"></span>`EVM_DYNAMIC_SIGNER_PROFILES_JSON` |  |  |
| <span id="evm_dynamic_node_profiles_json"></span>`EVM_DYNAMIC_NODE_PROFILES_JSON` |  |  |
| <span id="evm_dynamic_allow_private_endpoints"></span>`EVM_DYNAMIC_ALLOW_PRIVATE_ENDPOINTS` | `false` | `false` |
| <span id="evm_outbound_enabled"></span>`EVM_OUTBOUND_ENABLED` | `false` |  |
| <span id="tron_outbound_enabled"></span>`TRON_OUTBOUND_ENABLED` | `false` |  |
| <span id="tron_outbound_fee_limit_sun"></span>`TRON_OUTBOUND_FEE_LIMIT_SUN` | `15000000` | `15000000` |
| <span id="tron_canonical_confirmations"></span>`TRON_CANONICAL_CONFIRMATIONS` | `25` | `25` |
| <span id="ethereum_wallet_mnemonic"></span>`ETHEREUM_WALLET_MNEMONIC` |  |  |
| <span id="ethereum_wallet_passphrase"></span>`ETHEREUM_WALLET_PASSPHRASE` |  |  |
| <span id="bsc_wallet_mnemonic"></span>`BSC_WALLET_MNEMONIC` |  |  |
| <span id="bsc_wallet_passphrase"></span>`BSC_WALLET_PASSPHRASE` |  |  |
| <span id="bitcoin_wallet_mnemonic"></span>`BITCOIN_WALLET_MNEMONIC` |  |  |
| <span id="bitcoin_wallet_passphrase"></span>`BITCOIN_WALLET_PASSPHRASE` |  |  |
| <span id="tron_wallet_mnemonic"></span>`TRON_WALLET_MNEMONIC` |  |  |
| <span id="tron_wallet_passphrase"></span>`TRON_WALLET_PASSPHRASE` |  |  |
| <span id="solana_wallet_mnemonic"></span>`SOLANA_WALLET_MNEMONIC` |  |  |
| <span id="solana_wallet_passphrase"></span>`SOLANA_WALLET_PASSPHRASE` |  |  |
| <span id="xrpl_wallet_mnemonic"></span>`XRPL_WALLET_MNEMONIC` |  |  |
| <span id="xrpl_wallet_passphrase"></span>`XRPL_WALLET_PASSPHRASE` |  |  |

## Admin runtime environment

| Setting | Api default | In the template |
|---|---|---|
| `MODE` | `testnet` | `mainnet` |
| <span id="node_env"></span>`NODE_ENV` |  | `production` |
| <span id="database_url"></span>`DATABASE_URL` |  |  |
| <span id="adminforth_secret"></span>`ADMINFORTH_SECRET` |  |  |
| <span id="adminforth_bootstrap_email"></span>`ADMINFORTH_BOOTSTRAP_EMAIL` |  |  |
| <span id="adminforth_bootstrap_password"></span>`ADMINFORTH_BOOTSTRAP_PASSWORD` |  |  |
| <span id="fiatless_base_url"></span>`FIATLESS_BASE_URL` |  | `http://api:8080` |
| <span id="fiatless_api_key"></span>`FIATLESS_API_KEY` |  |  |
| <span id="console_docs_url"></span>`CONSOLE_DOCS_URL` |  |  |
| <span id="console_assistant_enabled"></span>`CONSOLE_ASSISTANT_ENABLED` |  |  |
| <span id="console_assistant_provider"></span>`CONSOLE_ASSISTANT_PROVIDER` |  |  |
| <span id="console_assistant_model"></span>`CONSOLE_ASSISTANT_MODEL` |  |  |
| <span id="anthropic_api_key"></span>`ANTHROPIC_API_KEY` |  |  |
| <span id="openai_api_key"></span>`OPENAI_API_KEY` |  |  |

## Other api settings

The api reads these too; the template does not set them.

| Setting | Api default |
|---|---|
| <span id="bitcoin_canonical_confirmations"></span>`BITCOIN_CANONICAL_CONFIRMATIONS` | `6` |
| <span id="bitcoin_canonical_max_reorg_depth"></span>`BITCOIN_CANONICAL_MAX_REORG_DEPTH` | `5` |
| <span id="bitcoin_history_index_rps"></span>`BITCOIN_HISTORY_INDEX_RPS` | `2` |
| <span id="bitcoin_outbound_confirmation_target"></span>`BITCOIN_OUTBOUND_CONFIRMATION_TARGET` | `6` |
| <span id="bitcoin_outbound_enabled"></span>`BITCOIN_OUTBOUND_ENABLED` | `false` |
| <span id="bitcoin_outbound_max_fee_rate"></span>`BITCOIN_OUTBOUND_MAX_FEE_RATE` | `500` |
| <span id="bitcoin_outbound_min_fee_rate"></span>`BITCOIN_OUTBOUND_MIN_FEE_RATE` | `2` |
| <span id="bitcoin_sweep_minimum_sat"></span>`BITCOIN_SWEEP_MINIMUM_SAT` | `100000` |
| <span id="bitcoin_wallet_address_type"></span>`BITCOIN_WALLET_ADDRESS_TYPE` | `p2tr` |
| <span id="bsc_scanner_prefetch_depth"></span>`BSC_SCANNER_PREFETCH_DEPTH` |  |
| <span id="ethereum_scanner_prefetch_depth"></span>`ETHEREUM_SCANNER_PREFETCH_DEPTH` |  |
| <span id="evm_canonical_confirmations"></span>`EVM_CANONICAL_CONFIRMATIONS` | `12` |
| <span id="evm_max_reorg_depth"></span>`EVM_MAX_REORG_DEPTH` | `0` |
| <span id="solana_canonical_confirmations"></span>`SOLANA_CANONICAL_CONFIRMATIONS` | `8` |
| <span id="solana_canonical_max_reorg_depth"></span>`SOLANA_CANONICAL_MAX_REORG_DEPTH` | `32` |
| <span id="solana_history_floor_slot"></span>`SOLANA_HISTORY_FLOOR_SLOT` | `0` |
| <span id="solana_outbound_enabled"></span>`SOLANA_OUTBOUND_ENABLED` | `false` |
| <span id="solana_rps"></span>`SOLANA_RPS` | `5.8` |
| <span id="tronscan_rps"></span>`TRONSCAN_RPS` | `5` |
| <span id="xrpl_history_floor_ledger"></span>`XRPL_HISTORY_FLOOR_LEDGER` | `0` |
| <span id="xrpl_outbound_enabled"></span>`XRPL_OUTBOUND_ENABLED` | `false` |
| <span id="xrpl_outbound_fee_drops"></span>`XRPL_OUTBOUND_FEE_DROPS` | `20` |
| <span id="xrpl_rps"></span>`XRPL_RPS` | `10` |
