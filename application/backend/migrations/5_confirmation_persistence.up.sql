BEGIN;

-- Confirmation policy rows are immutable, versioned decision snapshots. A
-- policy ID identifies the policy series and version identifies the exact
-- configuration that a transaction captured when it was first observed.
CREATE TABLE confirmation_policies (
    id UUID NOT NULL,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    version BIGINT NOT NULL CHECK (version > 0),
    mode VARCHAR(32) NOT NULL CHECK (mode IN (
        'count', 'safe_tag', 'finalized_tag', 'commitment', 'validated'
    )),
    required_confirmation_count BIGINT,
    target_phase VARCHAR(32),
    created_by VARCHAR(255) NOT NULL CHECK (btrim(created_by) <> ''),
    change_reason TEXT NOT NULL CHECK (btrim(change_reason) <> ''),
    activated_at TIMESTAMPTZ(6) NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id, version),
    CONSTRAINT uq_confirmation_policies_chain_version
        UNIQUE (id, version, blockchain_id),
    CONSTRAINT ck_confirmation_policies_configuration CHECK (
        (
            mode = 'count' AND
            required_confirmation_count IS NOT NULL AND
            required_confirmation_count > 0 AND
            target_phase IS NULL
        ) OR (
            mode = 'safe_tag' AND
            required_confirmation_count IS NULL AND
            target_phase = 'safe'
        ) OR (
            mode = 'finalized_tag' AND
            required_confirmation_count IS NULL AND
            target_phase = 'finalized'
        ) OR (
            mode = 'commitment' AND
            required_confirmation_count IS NULL AND
            target_phase IN ('confirmed', 'finalized')
        ) OR (
            mode = 'validated' AND
            required_confirmation_count IS NULL AND
            target_phase = 'validated'
        )
    ),
    CHECK (activated_at >= created_at)
);

CREATE INDEX idx_confirmation_policies_chain_activation
    ON confirmation_policies (blockchain_id, activated_at DESC, version DESC);

CREATE FUNCTION reject_confirmation_policy_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'confirmation policies are immutable; create a new version'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER confirmation_policies_immutable
BEFORE UPDATE OR DELETE ON confirmation_policies
FOR EACH ROW EXECUTE FUNCTION reject_confirmation_policy_mutation();

-- The head is the sole mutable selector for a network. Its blockchain primary
-- key guarantees that at most one policy version is active per network, while
-- the composite FK prevents selecting a version owned by another network.
CREATE TABLE confirmation_policy_heads (
    blockchain_id UUID PRIMARY KEY REFERENCES blockchains(id) ON DELETE RESTRICT,
    policy_id UUID NOT NULL,
    policy_version BIGINT NOT NULL,
    activated_by VARCHAR(255) NOT NULL CHECK (btrim(activated_by) <> ''),
    activation_reason TEXT NOT NULL CHECK (btrim(activation_reason) <> ''),
    activated_at TIMESTAMPTZ(6) NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT fk_confirmation_policy_heads_policy
        FOREIGN KEY (policy_id, policy_version, blockchain_id)
        REFERENCES confirmation_policies(id, version, blockchain_id)
        ON DELETE RESTRICT,
    CHECK (activated_at >= created_at),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_confirmation_policy_heads_policy
    ON confirmation_policy_heads (policy_id, policy_version, blockchain_id);

-- This is the protocol-neutral transaction envelope used by confirmation
-- scanners and the API. The effective policy fields are an immutable copy of
-- the version selected when the transaction was detected; later policy-head
-- changes therefore cannot rewrite transaction history.
CREATE TABLE chain_transactions (
    id UUID PRIMARY KEY,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    tx_hash TEXT NOT NULL CHECK (btrim(tx_hash) <> ''),
    inclusion_block_id UUID,
    inclusion_position BIGINT CHECK (inclusion_position >= 0),
    inclusion_block_hash TEXT,
    state VARCHAR(16) NOT NULL CHECK (state IN (
        'detected', 'confirming', 'confirmed', 'reverted'
    )),

    effective_policy_id UUID NOT NULL,
    effective_policy_version BIGINT NOT NULL,
    confirmation_mode VARCHAR(32) NOT NULL CHECK (confirmation_mode IN (
        'count', 'safe_tag', 'finalized_tag', 'commitment', 'validated'
    )),
    required_confirmation_count BIGINT,
    target_phase VARCHAR(32),

    current_confirmation_count BIGINT,
    remaining_confirmation_count BIGINT,
    progress_percent SMALLINT,
    required_position BIGINT CHECK (required_position >= 0),
    processed_position BIGINT CHECK (processed_position >= 0),
    current_phase VARCHAR(32),
    confirmation_calculated_at TIMESTAMPTZ(6) NOT NULL,
    scanner_stale BOOLEAN NOT NULL DEFAULT true,
    scanner_lag BIGINT CHECK (scanner_lag >= 0),

    fee NUMERIC,
    raw_fee TEXT,
    sender_address TEXT,
    recipient_address TEXT,
    confirmed_at TIMESTAMPTZ(6),
    reverted_at TIMESTAMPTZ(6),
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(metadata) = 'object'),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT uq_chain_transactions_chain_hash UNIQUE (blockchain_id, tx_hash),
    CONSTRAINT uq_chain_transactions_id_blockchain UNIQUE (id, blockchain_id),
    CONSTRAINT fk_chain_transactions_inclusion_block
        FOREIGN KEY (inclusion_block_id, blockchain_id)
        REFERENCES chain_blocks(id, blockchain_id)
        MATCH SIMPLE
        ON DELETE RESTRICT,
    CONSTRAINT fk_chain_transactions_policy
        FOREIGN KEY (effective_policy_id, effective_policy_version, blockchain_id)
        REFERENCES confirmation_policies(id, version, blockchain_id)
        ON DELETE RESTRICT,

    CONSTRAINT ck_chain_transactions_snapshot CHECK (
        (
            confirmation_mode = 'count' AND
            required_confirmation_count IS NOT NULL AND
            required_confirmation_count > 0 AND
            target_phase IS NULL
        ) OR (
            confirmation_mode = 'safe_tag' AND
            required_confirmation_count IS NULL AND
            target_phase = 'safe'
        ) OR (
            confirmation_mode = 'finalized_tag' AND
            required_confirmation_count IS NULL AND
            target_phase = 'finalized'
        ) OR (
            confirmation_mode = 'commitment' AND
            required_confirmation_count IS NULL AND
            target_phase IN ('confirmed', 'finalized')
        ) OR (
            confirmation_mode = 'validated' AND
            required_confirmation_count IS NULL AND
            target_phase = 'validated'
        )
    ),
    CONSTRAINT ck_chain_transactions_calculation_shape CHECK (
        (
            confirmation_mode = 'count' AND
            current_confirmation_count IS NOT NULL AND
            current_confirmation_count >= 0 AND
            remaining_confirmation_count IS NOT NULL AND
            remaining_confirmation_count >= 0 AND
            progress_percent IS NOT NULL AND
            progress_percent BETWEEN 0 AND 100 AND
            current_phase IS NULL AND
            (
                (current_confirmation_count < required_confirmation_count AND
                 remaining_confirmation_count = required_confirmation_count - current_confirmation_count) OR
                (current_confirmation_count >= required_confirmation_count AND
                 remaining_confirmation_count = 0)
            ) AND
            progress_percent = LEAST(
                100::numeric,
                FLOOR(
                    current_confirmation_count::numeric * 100 /
                    NULLIF(required_confirmation_count, 0)::numeric
                )
            ) AND
            (
                (state = 'reverted' AND required_position IS NULL) OR
                (
                    state <> 'reverted' AND
                    (
                        (inclusion_position IS NULL AND required_position IS NULL) OR
                        (inclusion_position IS NOT NULL AND
                         required_position = inclusion_position + required_confirmation_count - 1)
                    )
                )
            )
        ) OR (
            confirmation_mode <> 'count' AND
            current_confirmation_count IS NULL AND
            remaining_confirmation_count IS NULL AND
            progress_percent IS NULL AND
            required_position IS NULL AND
            current_phase IS NOT NULL AND
            (
                (confirmation_mode IN ('safe_tag', 'finalized_tag') AND
                 current_phase IN ('pending', 'included', 'safe', 'finalized')) OR
                (confirmation_mode = 'commitment' AND
                 current_phase IN ('pending', 'processed', 'confirmed', 'finalized')) OR
                (confirmation_mode = 'validated' AND
                 current_phase IN ('pending_validation', 'validated'))
            )
        )
    ),
    CONSTRAINT ck_chain_transactions_confirmation_state CHECK (
        (
            confirmation_mode = 'count' AND
            (
                (state IN ('detected', 'reverted') AND current_confirmation_count = 0) OR
                (state = 'confirming' AND current_confirmation_count > 0 AND
                 current_confirmation_count < required_confirmation_count) OR
                (state = 'confirmed' AND
                 current_confirmation_count >= required_confirmation_count)
            )
        ) OR (
            confirmation_mode <> 'count' AND
            (
                state = 'reverted' OR
                (state = 'detected' AND
                 ((confirmation_mode IN ('safe_tag', 'finalized_tag', 'commitment') AND current_phase = 'pending') OR
                  (confirmation_mode = 'validated' AND current_phase = 'pending_validation'))) OR
                (state = 'confirming' AND
                 ((confirmation_mode = 'safe_tag' AND current_phase = 'included') OR
                  (confirmation_mode = 'finalized_tag' AND current_phase IN ('included', 'safe')) OR
                  (confirmation_mode = 'commitment' AND
                   ((target_phase = 'confirmed' AND current_phase = 'processed') OR
                    (target_phase = 'finalized' AND current_phase IN ('processed', 'confirmed')))))) OR
                (state = 'confirmed' AND
                 ((confirmation_mode = 'safe_tag' AND current_phase IN ('safe', 'finalized')) OR
                  (confirmation_mode = 'finalized_tag' AND current_phase = 'finalized') OR
                  (confirmation_mode = 'commitment' AND
                   ((target_phase = 'confirmed' AND current_phase IN ('confirmed', 'finalized')) OR
                    (target_phase = 'finalized' AND current_phase = 'finalized'))) OR
                  (confirmation_mode = 'validated' AND current_phase = 'validated')))
            )
        )
    ),
    CONSTRAINT ck_chain_transactions_state_timestamps CHECK (
        (
            state IN ('detected', 'confirming') AND
            confirmed_at IS NULL AND reverted_at IS NULL
        ) OR (
            state = 'confirmed' AND
            confirmed_at IS NOT NULL AND reverted_at IS NULL
        ) OR (
            state = 'reverted' AND
            reverted_at IS NOT NULL AND
            (confirmed_at IS NULL OR reverted_at >= confirmed_at)
        )
    ),
    CONSTRAINT ck_chain_transactions_inclusion CHECK (
        (
            state = 'reverted' AND
            inclusion_block_id IS NULL AND
            inclusion_position IS NULL AND
            inclusion_block_hash IS NULL
        ) OR (
            state <> 'reverted' AND
            (inclusion_block_id IS NULL OR
             (inclusion_position IS NOT NULL AND inclusion_block_hash IS NOT NULL))
        )
    ),
    CONSTRAINT ck_chain_transactions_included_state CHECK (
        state NOT IN ('confirming', 'confirmed') OR inclusion_position IS NOT NULL
    ),
    CONSTRAINT ck_chain_transactions_fee CHECK (
        (fee IS NULL AND raw_fee IS NULL) OR
        (
            fee IS NOT NULL AND
            fee >= 0 AND
            fee::text NOT IN ('NaN', 'Infinity', '-Infinity') AND
            raw_fee IS NOT NULL AND btrim(raw_fee) <> ''
        )
    ),
    CONSTRAINT ck_chain_transactions_addresses CHECK (
        (sender_address IS NULL OR btrim(sender_address) <> '') AND
        (recipient_address IS NULL OR btrim(recipient_address) <> '')
    ),
    CHECK (confirmation_calculated_at >= created_at),
    CHECK (confirmed_at IS NULL OR confirmed_at >= created_at),
    CHECK (reverted_at IS NULL OR reverted_at >= created_at),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_chain_transactions_state
    ON chain_transactions (blockchain_id, state, updated_at, id);
CREATE INDEX idx_chain_transactions_policy
    ON chain_transactions (
        effective_policy_id, effective_policy_version, blockchain_id
    );
CREATE INDEX idx_chain_transactions_inclusion_block
    ON chain_transactions (inclusion_block_id)
    WHERE inclusion_block_id IS NOT NULL;
CREATE INDEX idx_chain_transactions_stale_scanner
    ON chain_transactions (blockchain_id, confirmation_calculated_at, id)
    WHERE scanner_stale;

CREATE FUNCTION validate_chain_transaction_snapshot()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    policy_mode VARCHAR(32);
    policy_required BIGINT;
    policy_target VARCHAR(32);
    block_position BIGINT;
    block_status VARCHAR(16);
    canonical_block_hash TEXT;
BEGIN
    IF TG_OP = 'UPDATE' AND (
        NEW.id IS DISTINCT FROM OLD.id OR
        NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
        NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
        NEW.effective_policy_id IS DISTINCT FROM OLD.effective_policy_id OR
        NEW.effective_policy_version IS DISTINCT FROM OLD.effective_policy_version OR
        NEW.confirmation_mode IS DISTINCT FROM OLD.confirmation_mode OR
        NEW.required_confirmation_count IS DISTINCT FROM OLD.required_confirmation_count OR
        NEW.target_phase IS DISTINCT FROM OLD.target_phase OR
        NEW.created_at IS DISTINCT FROM OLD.created_at
    ) THEN
        RAISE EXCEPTION 'chain transaction identity and confirmation policy snapshot are immutable'
            USING ERRCODE = '55000';
    END IF;

    SELECT mode, required_confirmation_count, target_phase
      INTO policy_mode, policy_required, policy_target
      FROM confirmation_policies
     WHERE id = NEW.effective_policy_id
       AND version = NEW.effective_policy_version
       AND blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'confirmation policy version does not belong to transaction blockchain'
            USING ERRCODE = '23503';
    END IF;

    IF NEW.confirmation_mode IS DISTINCT FROM policy_mode OR
       NEW.required_confirmation_count IS DISTINCT FROM policy_required OR
       NEW.target_phase IS DISTINCT FROM policy_target THEN
        RAISE EXCEPTION 'chain transaction confirmation snapshot differs from effective policy version'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.inclusion_block_id IS NOT NULL THEN
        SELECT position, status, block_hash
          INTO block_position, block_status, canonical_block_hash
          FROM chain_blocks
         WHERE id = NEW.inclusion_block_id
           AND blockchain_id = NEW.blockchain_id;

        IF NOT FOUND THEN
            RAISE EXCEPTION 'inclusion block does not belong to transaction blockchain'
                USING ERRCODE = '23503';
        END IF;
        IF block_status = 'skipped' OR
           block_position IS DISTINCT FROM NEW.inclusion_position OR
           canonical_block_hash IS DISTINCT FROM NEW.inclusion_block_hash THEN
            RAISE EXCEPTION 'inclusion block is skipped or its position/hash differs from transaction inclusion'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.state IN ('confirming', 'confirmed') AND block_status <> 'canonical' THEN
            RAISE EXCEPTION 'confirming or confirmed transaction must reference a canonical inclusion block'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

CREATE TRIGGER chain_transactions_snapshot_guard
BEFORE INSERT OR UPDATE ON chain_transactions
FOR EACH ROW EXECUTE FUNCTION validate_chain_transaction_snapshot();

-- Reorg writes are child-first: clear/revert the linked transactions and then
-- orphan the block in the same database transaction. The deferred check sees
-- the final transaction state at commit and prevents a canonicality change
-- from leaving a confirming/confirmed row anchored to an orphaned block.
CREATE FUNCTION validate_chain_block_confirmation_links()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM chain_transactions transaction_snapshot
         WHERE transaction_snapshot.inclusion_block_id = NEW.id
           AND transaction_snapshot.blockchain_id = NEW.blockchain_id
           AND transaction_snapshot.state IN ('confirming', 'confirmed')
           AND (
               NEW.status <> 'canonical' OR
               transaction_snapshot.inclusion_position IS DISTINCT FROM NEW.position OR
               transaction_snapshot.inclusion_block_hash IS DISTINCT FROM NEW.block_hash
           )
    ) THEN
        RAISE EXCEPTION 'canonical inclusion block still has confirming or confirmed transactions'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE CONSTRAINT TRIGGER chain_blocks_confirmation_links_guard
AFTER UPDATE ON chain_blocks
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION validate_chain_block_confirmation_links();

-- One canonical event can now point at its protocol-neutral transaction. The
-- composite FK is intentionally blockchain-scoped so an event cannot attach
-- itself to a same-hash transaction from another network.
ALTER TABLE chain_events
    ADD COLUMN chain_transaction_id UUID;

ALTER TABLE chain_events
    ADD CONSTRAINT fk_chain_events_chain_transaction
    FOREIGN KEY (chain_transaction_id, blockchain_id)
    REFERENCES chain_transactions(id, blockchain_id)
    MATCH SIMPLE
    ON DELETE RESTRICT;

CREATE INDEX idx_chain_events_chain_transaction
    ON chain_events (chain_transaction_id)
    WHERE chain_transaction_id IS NOT NULL;

COMMENT ON COLUMN chain_transactions.fee IS
    'Exact transaction fee stored as unbounded PostgreSQL NUMERIC (no typmod).';
COMMENT ON COLUMN chain_transactions.raw_fee IS
    'Canonical fee representation received from the chain before normalization.';
COMMENT ON COLUMN chain_transactions.scanner_stale IS
    'True when confirmation progress was calculated from an out-of-date scanner checkpoint.';

COMMIT;
