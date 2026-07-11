-- Logical asset identity (one row per coin, e.g. USDT). Created first because
-- chains.native_coin_id and tokens.coin_id reference it.
CREATE TABLE IF NOT EXISTS coins (
    id UUID PRIMARY KEY,
    code VARCHAR(100) NOT NULL UNIQUE,
    name VARCHAR(255) NOT NULL,
    symbol VARCHAR(50) NOT NULL,
    logo_url TEXT,
    yahoo_symbol VARCHAR(50),
    is_active BOOLEAN NOT NULL DEFAULT true,
    meta JSONB,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Logical blockchain identity (one row per chain family, e.g. Tron). The
-- concrete networks live in the blockchains table below and point back here.
CREATE TABLE IF NOT EXISTS chains (
    id UUID PRIMARY KEY,
    code VARCHAR(100) NOT NULL UNIQUE,
    name VARCHAR(255) NOT NULL,
    symbol VARCHAR(50) NOT NULL,
    native_coin_id UUID REFERENCES coins(id),
    logo_url TEXT,
    is_active BOOLEAN NOT NULL DEFAULT true,
    meta JSONB,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Concrete network of a chain (e.g. Tron MAINNET). Referenced by tokens and
-- other tables; chain_id links it to its logical parent.
CREATE TABLE IF NOT EXISTS blockchains (
    id UUID PRIMARY KEY,
    chain_id UUID NOT NULL REFERENCES chains(id),
    name VARCHAR(255) NOT NULL,
    symbol VARCHAR(50) NOT NULL,
    network VARCHAR(50),
    logo_url TEXT,
    explorer_url TEXT,
    meta JSONB,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Concrete on-chain deployment of a coin. coin_id is the logical asset;
-- blockchain_id is the network it lives on.
CREATE TABLE IF NOT EXISTS tokens (
    id UUID PRIMARY KEY,
    coin_id UUID NOT NULL REFERENCES coins(id),
    contract_address VARCHAR(255),
    type VARCHAR(50),
    name VARCHAR(255) NOT NULL,
    symbol VARCHAR(50) NOT NULL,
    decimals INTEGER NOT NULL,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id),
    logo_url TEXT,
    yahoo_symbol VARCHAR(50),
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Create wallets_meta table with foreign key to blockchains
CREATE TABLE IF NOT EXISTS wallet_meta (
    id UUID PRIMARY KEY,
    main_wallet VARCHAR(255) NOT NULL,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id),
    last_index INTEGER
);

-- Create wallets table with foreign key to wallets_meta
CREATE TABLE IF NOT EXISTS wallets (
    id UUID PRIMARY KEY,
    address VARCHAR(255) NOT NULL,
    meta_id UUID NOT NULL REFERENCES wallet_meta(id),
    index INTEGER NOT NULL,
    derivation_path VARCHAR(255) NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS transactions (
    id UUID PRIMARY KEY,
    tx_id VARCHAR(255) NOT NULL,
    type VARCHAR(255) NOT NULL,
    token_id UUID NOT NULL REFERENCES tokens(id),
    to_address VARCHAR(255) NOT NULL,
    amount DECIMAL(38, 18) NOT NULL,
    fee DECIMAL(38, 18) NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS blockchain_parse_errors (
    blockchain_id UUID NOT NULL PRIMARY KEY REFERENCES blockchains(id),
    block_number BIGINT,
    retries INT DEFAULT 0,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS blockchain_parses (
    blockchain_id UUID NOT NULL PRIMARY KEY REFERENCES blockchains(id),
    last_block_number BIGINT,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS sweeping_sessions (
    id UUID PRIMARY KEY,
    wallet_meta_id UUID NOT NULL REFERENCES wallet_meta(id),
    token_id UUID NOT NULL REFERENCES tokens(id),
    min_amount_threshold DECIMAL(38, 18) NOT NULL,
    status VARCHAR(50) NOT NULL DEFAULT 'PENDING',
    meta JSONB,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS sweeps (
    transaction_id UUID NOT NULL PRIMARY KEY REFERENCES transactions(id),
    sweeping_session_id UUID NOT NULL REFERENCES sweeping_sessions(id),
    error_message TEXT,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS utxos (
    id UUID PRIMARY KEY,
    transaction_id UUID NOT NULL REFERENCES transactions(id),
    vout INTEGER NOT NULL,
    scriptpubkeybytes BYTEA NOT NULL,
    address VARCHAR(255) NOT NULL,
    amount DECIMAL(38, 18) NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE TABLE IF NOT EXISTS admin_users (
    id UUID PRIMARY KEY,
    email VARCHAR(255) NOT NULL UNIQUE,
    password_hash VARCHAR(255) NOT NULL,
    role VARCHAR(255) NOT NULL,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

CREATE INDEX idx_tokens_blockchain_id ON tokens(blockchain_id);
CREATE INDEX idx_tokens_symbol ON tokens(symbol);
CREATE INDEX idx_tokens_contract_address ON tokens(contract_address);
CREATE INDEX idx_tokens_coin_id ON tokens(coin_id);
CREATE INDEX idx_blockchains_chain_id ON blockchains(chain_id);
-- One deployment per (network, contract); native coins (NULL contract) are
-- unique per network via the empty-string coalesce.
CREATE UNIQUE INDEX uq_tokens_blockchain_contract
    ON tokens(blockchain_id, COALESCE(contract_address, ''));
-- One row per concrete network of a chain.
CREATE UNIQUE INDEX uq_blockchains_chain_network
    ON blockchains(chain_id, network);
CREATE INDEX idx_wallets_address ON wallets(address);
CREATE INDEX idx_wallets_meta_blockchain_main_wallet ON wallet_meta(blockchain_id, main_wallet);
CREATE UNIQUE INDEX IF NOT EXISTS uq_transactions_dedup
    ON transactions (tx_id, token_id, to_address, amount);
CREATE UNIQUE INDEX IF NOT EXISTS uq_wallets_meta_index
    ON wallets (meta_id, "index");
