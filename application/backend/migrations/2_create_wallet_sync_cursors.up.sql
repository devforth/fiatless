-- Wallet history sync (internal/walletsync): one cursor row per
-- (provider, stream, blockchain, wallet[, token contract]) remembers how far a
-- history source has been consumed for that wallet, the last error, and when
-- the wallet's initial backfill finished. The ledger itself stays in
-- transactions; a cursor is engine-internal resume state only.
CREATE TABLE IF NOT EXISTS wallet_sync_cursors (
    id UUID PRIMARY KEY,
    provider VARCHAR(50) NOT NULL,
    stream VARCHAR(50) NOT NULL,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id),
    wallet_id UUID REFERENCES wallets(id),
    wallet_address VARCHAR(255) NOT NULL,
    token_id UUID REFERENCES tokens(id),
    token_contract VARCHAR(255),
    last_block_number BIGINT,
    last_block_timestamp BIGINT,
    last_tx_id VARCHAR(255),
    last_page_token VARCHAR(512),
    backfill_completed_at TIMESTAMP,
    last_synced_at TIMESTAMP,
    last_error TEXT,
    created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Native streams carry a NULL token_contract; the empty-string coalesce keeps
-- them unique per (provider, stream, blockchain, wallet), mirroring
-- uq_tokens_blockchain_contract.
CREATE UNIQUE INDEX IF NOT EXISTS uq_wallet_sync_cursors_stream
    ON wallet_sync_cursors (provider, stream, blockchain_id, wallet_address, COALESCE(token_contract, ''));
CREATE INDEX IF NOT EXISTS idx_wallet_sync_cursors_blockchain
    ON wallet_sync_cursors(blockchain_id);
