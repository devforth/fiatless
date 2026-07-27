BEGIN;

-- An allowlist revision is a complete, immutable parsing configuration for one
-- concrete network. Scanners pin a revision for an entire batch and persist it
-- on the checkpoint/events they create, so a mid-scan configuration change
-- cannot silently change the set of recognized assets.
CREATE TABLE asset_allowlist_revisions (
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    revision BIGINT NOT NULL CHECK (revision > 0),
    manifest JSONB NOT NULL CHECK (jsonb_typeof(manifest) = 'array'),
    asset_count INTEGER NOT NULL CHECK (asset_count >= 0 AND asset_count = jsonb_array_length(manifest)),
    content_hash VARCHAR(128) NOT NULL CHECK (btrim(content_hash) <> ''),
    created_by VARCHAR(255) NOT NULL CHECK (btrim(created_by) <> ''),
    activated_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (blockchain_id, revision),
    UNIQUE (blockchain_id, content_hash)
);

-- `tokens` remains the compatibility-facing deployment record. This sidecar
-- supplies a chain-canonical identity and amount representation without
-- changing any existing token writer. The network scopes asset_key, so native
-- is always `native`; examples for non-native assets are:
--   evm:erc20:<lowercase-address>
--   tron:trc20:<base58-address>
--   solana:<token-program-id>:<mint>
--   xrpl:<canonical-currency>:<issuer>
-- The legacy link is optional: new Solana and XRPL issued assets do not need to
-- invent values for tokens.contract_address or tokens.decimals. Existing rows
-- use their token UUID as the new asset UUID, which makes later projections
-- deterministic without changing the old table.
CREATE UNIQUE INDEX uq_tokens_id_blockchain
    ON tokens (id, blockchain_id);

CREATE TABLE chain_assets (
    id UUID PRIMARY KEY,
    legacy_token_id UUID UNIQUE,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    asset_key TEXT NOT NULL CHECK (btrim(asset_key) <> ''),
    standard VARCHAR(32) NOT NULL CHECK (standard IN (
        'native',
        'evm_erc20',
        'tron_trc10',
        'tron_trc20',
        'solana_spl',
        'solana_token_2022',
        'xrpl_issued',
        'legacy_contract'
    )),
    amount_model VARCHAR(32) NOT NULL CHECK (amount_model IN ('atomic_integer', 'xrpl_decimal')),
    decimals INTEGER CHECK (decimals BETWEEN 0 AND 255),
    identity JSONB NOT NULL CHECK (jsonb_typeof(identity) = 'object'),
    registered_revision BIGINT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_chain_assets_blockchain_key UNIQUE (blockchain_id, asset_key),
    CONSTRAINT uq_chain_assets_id_blockchain UNIQUE (id, blockchain_id),
    CONSTRAINT fk_chain_assets_legacy_token
        FOREIGN KEY (legacy_token_id, blockchain_id)
        REFERENCES tokens(id, blockchain_id)
        MATCH SIMPLE
        ON DELETE RESTRICT,
    CONSTRAINT fk_chain_assets_registered_revision
        FOREIGN KEY (blockchain_id, registered_revision)
        REFERENCES asset_allowlist_revisions(blockchain_id, revision)
        ON DELETE RESTRICT,
    CONSTRAINT ck_chain_assets_amount_model CHECK (
        (amount_model = 'atomic_integer' AND decimals IS NOT NULL) OR
        (amount_model = 'xrpl_decimal' AND decimals IS NULL)
    ),
    CONSTRAINT ck_chain_assets_native_key CHECK (standard <> 'native' OR asset_key = 'native')
);

-- Bootstrap only canonical asset metadata and the first immutable allowlist.
-- This does not create a live checkpoint or redirect any legacy writer. The
-- compatibility fallback makes pre-v1 custom token types visible but prevents
-- a future scanner from mistaking them for a known standard.
WITH asset_rows AS (
    SELECT
        t.id AS asset_id,
        t.id AS legacy_token_id,
        t.blockchain_id,
        CASE
            WHEN t.type = 'NATIVE' OR NULLIF(t.contract_address, '') IS NULL THEN 'native'
            WHEN t.type IN ('ERC-20', 'BEP-20') THEN 'evm_erc20'
            WHEN t.type = 'TRC-10' THEN 'tron_trc10'
            WHEN t.type = 'TRC-20' THEN 'tron_trc20'
            ELSE 'legacy_contract'
        END AS standard,
        CASE
            WHEN t.type = 'NATIVE' OR NULLIF(t.contract_address, '') IS NULL THEN 'native'
            WHEN t.type IN ('ERC-20', 'BEP-20') THEN 'evm:erc20:' || lower(t.contract_address)
            WHEN t.type = 'TRC-10' THEN 'tron:trc10:' || t.contract_address
            WHEN t.type = 'TRC-20' THEN 'tron:trc20:' || t.contract_address
            ELSE 'legacy:' || t.contract_address
        END AS asset_key,
        'atomic_integer'::text AS amount_model,
        t.decimals,
        CASE
            WHEN t.type = 'NATIVE' OR NULLIF(t.contract_address, '') IS NULL
                THEN jsonb_build_object('kind', 'native')
            WHEN t.type IN ('ERC-20', 'BEP-20')
                THEN jsonb_build_object('contract_address', lower(t.contract_address))
            ELSE jsonb_build_object('contract_address', t.contract_address)
        END AS identity,
        c.is_active
    FROM tokens t
    JOIN coins c ON c.id = t.coin_id
), manifests AS (
    SELECT
        b.id AS blockchain_id,
        COALESCE(
            jsonb_agg(
                jsonb_build_object(
                    'asset_id', ar.asset_id,
                    'legacy_token_id', ar.legacy_token_id,
                    'asset_key', ar.asset_key,
                    'standard', ar.standard,
                    'amount_model', ar.amount_model,
                    'decimals', ar.decimals,
                    'identity', ar.identity
                ) ORDER BY ar.asset_key
            ) FILTER (WHERE ar.asset_id IS NOT NULL AND ar.is_active),
            '[]'::jsonb
        ) AS manifest
    FROM blockchains b
    LEFT JOIN asset_rows ar ON ar.blockchain_id = b.id
    GROUP BY b.id
), inserted_revisions AS (
    INSERT INTO asset_allowlist_revisions (
        blockchain_id,
        revision,
        manifest,
        asset_count,
        content_hash,
        created_by,
        activated_at
    )
    SELECT
        blockchain_id,
        1,
        manifest,
        jsonb_array_length(manifest),
        md5(manifest::text),
        'migration:3_chain_event_foundation',
        CURRENT_TIMESTAMP
    FROM manifests
    ON CONFLICT (blockchain_id, revision) DO NOTHING
    RETURNING blockchain_id
)
INSERT INTO chain_assets (
    id,
    legacy_token_id,
    blockchain_id,
    asset_key,
    standard,
    amount_model,
    decimals,
    identity,
    registered_revision
)
SELECT
    ar.asset_id,
    ar.legacy_token_id,
    ar.blockchain_id,
    ar.asset_key,
    ar.standard,
    ar.amount_model,
    ar.decimals,
    ar.identity,
    1
FROM asset_rows ar
JOIN inserted_revisions r ON r.blockchain_id = ar.blockchain_id
ON CONFLICT (id) DO NOTHING;

-- Chain/network/asset codec identity is part of every canonical request hash
-- and signer decision. Lifecycle changes belong in chains.is_active and
-- chain_asset_states; changing identity in place would reinterpret queued or
-- completed commands and break idempotent replay. New identity requires a new
-- row/UUID instead.
CREATE FUNCTION reject_chain_codec_identity_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.id IS DISTINCT FROM NEW.id OR OLD.code IS DISTINCT FROM NEW.code THEN
        RAISE EXCEPTION 'chain codec identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER chains_codec_identity_immutable
BEFORE UPDATE ON chains
FOR EACH ROW EXECUTE FUNCTION reject_chain_codec_identity_mutation();

CREATE FUNCTION reject_blockchain_codec_identity_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF OLD.id IS DISTINCT FROM NEW.id
        OR OLD.chain_id IS DISTINCT FROM NEW.chain_id
        OR OLD.network IS DISTINCT FROM NEW.network THEN
        RAISE EXCEPTION 'blockchain codec identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER blockchains_codec_identity_immutable
BEFORE UPDATE ON blockchains
FOR EACH ROW EXECUTE FUNCTION reject_blockchain_codec_identity_mutation();

CREATE FUNCTION reject_chain_asset_identity_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'chain asset identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.id IS DISTINCT FROM NEW.id
        OR OLD.legacy_token_id IS DISTINCT FROM NEW.legacy_token_id
        OR OLD.blockchain_id IS DISTINCT FROM NEW.blockchain_id
        OR OLD.asset_key IS DISTINCT FROM NEW.asset_key
        OR OLD.standard IS DISTINCT FROM NEW.standard
        OR OLD.amount_model IS DISTINCT FROM NEW.amount_model
        OR OLD.decimals IS DISTINCT FROM NEW.decimals
        OR OLD.identity IS DISTINCT FROM NEW.identity
        OR OLD.registered_revision IS DISTINCT FROM NEW.registered_revision THEN
        RAISE EXCEPTION 'chain asset identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER chain_assets_identity_immutable
BEFORE UPDATE OR DELETE ON chain_assets
FOR EACH ROW EXECUTE FUNCTION reject_chain_asset_identity_mutation();

CREATE FUNCTION reject_asset_allowlist_revision_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'asset allowlist revisions are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER asset_allowlist_revisions_immutable
BEFORE UPDATE OR DELETE ON asset_allowlist_revisions
FOR EACH ROW EXECUTE FUNCTION reject_asset_allowlist_revision_mutation();

-- More than one observed block may exist at a height/slot during a reorg, but
-- only one may be canonical. A skipped Solana slot is represented by a NULL
-- hash and status=skipped, and is also unique/canonical for its position.
CREATE TABLE chain_blocks (
    id UUID PRIMARY KEY,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    position BIGINT NOT NULL CHECK (position >= 0),
    block_hash TEXT,
    parent_hash TEXT,
    block_time TIMESTAMPTZ,
    status VARCHAR(16) NOT NULL CHECK (status IN ('observed', 'canonical', 'orphaned', 'skipped')),
    finality VARCHAR(16) NOT NULL CHECK (finality IN ('provisional', 'confirmed', 'finalized')),
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(metadata) = 'object'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_chain_blocks_id_blockchain UNIQUE (id, blockchain_id),
    CONSTRAINT ck_chain_blocks_hash CHECK (
        (status = 'skipped' AND block_hash IS NULL) OR
        (status <> 'skipped' AND block_hash IS NOT NULL AND btrim(block_hash) <> '')
    )
);

CREATE UNIQUE INDEX uq_chain_blocks_hashed_identity
    ON chain_blocks (blockchain_id, position, block_hash)
    WHERE block_hash IS NOT NULL;
CREATE UNIQUE INDEX uq_chain_blocks_skipped_identity
    ON chain_blocks (blockchain_id, position)
    WHERE block_hash IS NULL;
CREATE UNIQUE INDEX uq_chain_blocks_canonical_position
    ON chain_blocks (blockchain_id, position)
    WHERE status IN ('canonical', 'skipped');
CREATE INDEX idx_chain_blocks_parent_hash
    ON chain_blocks (blockchain_id, parent_hash);

-- next_position is deliberately the next unit of work, not the last processed
-- height. No rows are copied from blockchain_parses here: adapter cutover must
-- be explicit and can therefore validate each chain's old cursor semantics.
CREATE TABLE chain_sync_checkpoints (
    id UUID PRIMARY KEY,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    stream VARCHAR(100) NOT NULL CHECK (btrim(stream) <> ''),
    next_position BIGINT NOT NULL CHECK (next_position >= 0),
    last_block_id UUID,
    last_block_hash TEXT,
    allowlist_revision BIGINT NOT NULL,
    version BIGINT NOT NULL DEFAULT 0 CHECK (version >= 0),
    lease_owner VARCHAR(255),
    lease_expires_at TIMESTAMPTZ,
    last_error TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_chain_sync_checkpoints_stream UNIQUE (blockchain_id, stream),
    CONSTRAINT fk_chain_sync_checkpoints_block
        FOREIGN KEY (last_block_id, blockchain_id)
        REFERENCES chain_blocks(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_chain_sync_checkpoints_allowlist
        FOREIGN KEY (blockchain_id, allowlist_revision)
        REFERENCES asset_allowlist_revisions(blockchain_id, revision)
        ON DELETE RESTRICT,
    CONSTRAINT ck_chain_sync_checkpoints_lease CHECK (
        (lease_owner IS NULL AND lease_expires_at IS NULL) OR
        (lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND lease_expires_at IS NOT NULL)
    )
);

-- A canonical event key is independent of provenance, so a historical indexer
-- observation and a later live-node observation converge on the same row.
-- Indexer rows may carry block coordinates without creating authoritative
-- chain_blocks; node rows must be anchored to a parsed block.
CREATE TABLE chain_events (
    id UUID PRIMARY KEY,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    block_id UUID,
    block_position BIGINT CHECK (block_position >= 0),
    block_hash TEXT,
    event_key TEXT NOT NULL CHECK (btrim(event_key) <> ''),
    tx_id TEXT NOT NULL CHECK (btrim(tx_id) <> ''),
    event_kind VARCHAR(64) NOT NULL CHECK (btrim(event_kind) <> ''),
    source VARCHAR(16) NOT NULL CHECK (source IN ('node', 'indexer')),
    status VARCHAR(16) NOT NULL CHECK (status IN ('observed', 'canonical', 'orphaned')),
    finality VARCHAR(16) NOT NULL CHECK (finality IN ('provisional', 'confirmed', 'finalized')),
    allowlist_revision BIGINT NOT NULL,
    event_time TIMESTAMPTZ,
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(metadata) = 'object'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_chain_events_blockchain_key UNIQUE (blockchain_id, event_key),
    CONSTRAINT uq_chain_events_id_blockchain UNIQUE (id, blockchain_id),
    CONSTRAINT fk_chain_events_block
        FOREIGN KEY (block_id, blockchain_id)
        REFERENCES chain_blocks(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_chain_events_allowlist
        FOREIGN KEY (blockchain_id, allowlist_revision)
        REFERENCES asset_allowlist_revisions(blockchain_id, revision)
        ON DELETE RESTRICT,
    CONSTRAINT ck_chain_events_node_block CHECK (source <> 'node' OR block_id IS NOT NULL)
);

CREATE INDEX idx_chain_events_tx_id ON chain_events (blockchain_id, tx_id);
CREATE INDEX idx_chain_events_block ON chain_events (block_id);

-- Effects are signed state deltas. NUMERIC intentionally has no precision or
-- scale typmod: it can store large atomic integers and XRPL issued-currency
-- decimals without DECIMAL(38,18) truncation. raw_amount preserves the chain's
-- canonical source representation for audit/re-decoding. BTC UTXO effects use
-- utxo_created/utxo_spent and record the outpoint/script class in metadata.
CREATE TABLE chain_effects (
    id UUID PRIMARY KEY,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    event_id UUID NOT NULL,
    effect_key TEXT NOT NULL CHECK (btrim(effect_key) <> ''),
    effect_index INTEGER NOT NULL CHECK (effect_index >= 0),
    chain_asset_id UUID NOT NULL,
    wallet_id UUID REFERENCES wallets(id) ON DELETE SET NULL,
    address TEXT NOT NULL CHECK (btrim(address) <> ''),
    amount NUMERIC NOT NULL CHECK (
        amount <> 0 AND amount::text NOT IN ('NaN', 'Infinity', '-Infinity')
    ),
    raw_amount TEXT NOT NULL CHECK (btrim(raw_amount) <> ''),
    kind VARCHAR(32) NOT NULL CHECK (kind IN ('balance_delta', 'fee', 'utxo_created', 'utxo_spent')),
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(metadata) = 'object'),
    created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT fk_chain_effects_event
        FOREIGN KEY (event_id, blockchain_id)
        REFERENCES chain_events(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_chain_effects_asset
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES chain_assets(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT uq_chain_effects_event_key UNIQUE (event_id, effect_key),
    CONSTRAINT uq_chain_effects_event_index UNIQUE (event_id, effect_index)
);

CREATE INDEX idx_chain_effects_asset_address
    ON chain_effects (chain_asset_id, address);
CREATE INDEX idx_chain_effects_wallet
    ON chain_effects (wallet_id) WHERE wallet_id IS NOT NULL;

COMMENT ON COLUMN chain_effects.amount IS
    'Signed exact state delta stored as unbounded PostgreSQL NUMERIC (no typmod).';
COMMENT ON COLUMN chain_effects.raw_amount IS
    'Canonical amount representation received from the node/indexer before normalization.';
COMMENT ON COLUMN chain_sync_checkpoints.next_position IS
    'Next block height, Solana slot, or XRPL validated ledger index to process.';

COMMIT;
