BEGIN;

-- Canonical reorg handling never rewrites terminal withdrawal, reservation,
-- nonce-allocation, or posting evidence. This case is the durable overlay that
-- keeps the exact signed transaction and affected accounts fenced until the same
-- transaction reappears. Operator-attention cases remain fenced.
--
-- Every protocol signed_transaction_intents admits participates. An orphaned
-- CONFIRMED withdrawal has the same meaning on Tron, Solana, XRPL and Bitcoin as
-- on EVM -- the ledger holds a debit for a payment that is no longer on the
-- chain -- and a case that cannot be opened there leaves that debit standing
-- with no fence and no operator signal.
CREATE TABLE outbound_canonical_reorg_cases (
    id UUID PRIMARY KEY,
    withdrawal_id UUID NOT NULL,
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES blockchains(id) ON DELETE RESTRICT,
    chain_asset_id UUID NOT NULL,
    chain_transaction_id UUID NOT NULL,
    signed_transaction_intent_id UUID NOT NULL,
    -- NULL off EIP-155, mirroring ck_signed_transaction_intents_protocol_nonce:
    -- only an EVM intent owns a nonce allocation. The pairing is not restated as
    -- a CHECK here because this column has no protocol of its own to compare
    -- against; the insert guard asserts it equals the intent's own value, which
    -- is the stronger statement -- it also catches a case naming ANOTHER
    -- withdrawal's allocation.
    evm_nonce_allocation_id UUID,
    generation BIGINT NOT NULL CHECK (generation > 0),
    status VARCHAR(32) NOT NULL DEFAULT 'open' CHECK (status IN (
        'open', 'reappeared', 'operator_attention', 'resolved'
    )),
    -- 32 bytes on EVM, Tron, Bitcoin and XRPL; 64 for a Solana signature. Every
    -- lane normalizes to the 0x-prefixed lowercase form before the hash reaches
    -- the database, so this is a length union and never a second spelling: a
    -- bare-hex alternative would admit a value that could never join to
    -- chain_transactions, which holds only the prefixed form.
    tx_hash TEXT NOT NULL CHECK (
        tx_hash ~ '^0x[0-9a-f]{64}$' OR tx_hash ~ '^0x[0-9a-f]{128}$'
    ),
    former_withdrawal_status VARCHAR(16) NOT NULL CHECK (
        former_withdrawal_status IN ('broadcast', 'confirming', 'confirmed', 'failed')
    ),
    former_transaction_state VARCHAR(16) NOT NULL CHECK (
        former_transaction_state IN ('detected', 'confirming', 'confirmed')
    ),
    former_inclusion_block_id UUID NOT NULL,
    former_inclusion_position BIGINT NOT NULL CHECK (former_inclusion_position >= 0),
    former_inclusion_block_hash TEXT NOT NULL CHECK (btrim(former_inclusion_block_hash) <> ''),
    reason_code VARCHAR(100) NOT NULL DEFAULT 'canonical_chain_reorg'
        CHECK (reason_code = 'canonical_chain_reorg'),
    audit_event_id UUID REFERENCES audit_events(id) ON DELETE RESTRICT,
    detected_at TIMESTAMPTZ(6) NOT NULL,
    reappeared_at TIMESTAMPTZ(6),
    operator_attention_at TIMESTAMPTZ(6),
    resolved_at TIMESTAMPTZ(6),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_outbound_canonical_reorg_case_generation
        UNIQUE (withdrawal_id, generation),
    CONSTRAINT uq_outbound_canonical_reorg_case_scope
        UNIQUE (id, project_id, blockchain_id),
    CONSTRAINT fk_outbound_canonical_reorg_case_withdrawal
        FOREIGN KEY (withdrawal_id, project_id, blockchain_id, chain_asset_id)
        REFERENCES withdrawals(id, project_id, blockchain_id, chain_asset_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_canonical_reorg_case_transaction
        FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES chain_transactions(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_canonical_reorg_case_intent
        FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id)
        REFERENCES signed_transaction_intents(id, withdrawal_id, blockchain_id)
        ON DELETE RESTRICT,
    -- MATCH SIMPLE, spelled out because it is load-bearing rather than a
    -- default: a non-EVM case carries a NULL allocation with a NOT NULL
    -- withdrawal and blockchain, and only MATCH SIMPLE lets that row exist. The
    -- allocation is therefore checked by the insert guard as well, which is what
    -- keeps the EVM arm from relying on a constraint that has stopped firing.
    CONSTRAINT fk_outbound_canonical_reorg_case_nonce
        FOREIGN KEY (evm_nonce_allocation_id, withdrawal_id, blockchain_id)
        REFERENCES evm_nonce_allocations(id, withdrawal_id, blockchain_id)
        MATCH SIMPLE
        ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_canonical_reorg_case_former_block
        FOREIGN KEY (former_inclusion_block_id, blockchain_id)
        REFERENCES chain_blocks(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT ck_outbound_canonical_reorg_case_former_state CHECK (
        (former_transaction_state = 'detected' AND former_withdrawal_status IN (
            'broadcast', 'confirming'
        )) OR
        (former_transaction_state = 'confirming' AND former_withdrawal_status IN (
            'broadcast', 'confirming'
        )) OR
        (former_transaction_state = 'confirmed' AND former_withdrawal_status IN (
            'broadcast', 'confirming', 'confirmed', 'failed'
        ))
    ),
    CONSTRAINT ck_outbound_canonical_reorg_case_lifecycle CHECK (
        (
            status = 'open' AND reappeared_at IS NULL AND
            operator_attention_at IS NULL AND resolved_at IS NULL
        ) OR (
            status = 'reappeared' AND reappeared_at IS NOT NULL AND
            operator_attention_at IS NULL AND resolved_at IS NULL
        ) OR (
            status = 'operator_attention' AND operator_attention_at IS NOT NULL AND
            resolved_at IS NULL
        ) OR (
            status = 'resolved' AND resolved_at IS NOT NULL AND
            reappeared_at IS NOT NULL AND operator_attention_at IS NULL
        )
    ),
    CHECK (detected_at >= created_at - INTERVAL '10 minutes'),
    CHECK (reappeared_at IS NULL OR reappeared_at >= detected_at),
    CHECK (operator_attention_at IS NULL OR operator_attention_at >= detected_at),
    CHECK (resolved_at IS NULL OR resolved_at >= detected_at),
    CHECK (resolved_at IS NULL OR reappeared_at IS NULL OR resolved_at >= reappeared_at),
    CHECK (updated_at >= created_at)
);

CREATE UNIQUE INDEX uq_outbound_canonical_reorg_case_current
    ON outbound_canonical_reorg_cases (withdrawal_id)
    WHERE status <> 'resolved';
CREATE INDEX idx_outbound_canonical_reorg_cases_open
    ON outbound_canonical_reorg_cases (status, detected_at, id)
    WHERE status <> 'resolved';
CREATE INDEX idx_outbound_canonical_reorg_cases_transaction
    ON outbound_canonical_reorg_cases (chain_transaction_id, generation);

CREATE FUNCTION validate_new_outbound_canonical_reorg_case()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    withdrawal_status VARCHAR(16);
    withdrawal_transaction_id UUID;
    withdrawal_tx_hash TEXT;
    transaction_hash TEXT;
    transaction_state VARCHAR(16);
    intent_protocol VARCHAR(16);
    intent_tx_hash TEXT;
    intent_nonce_id UUID;
    block_position BIGINT;
    block_hash TEXT;
    audit_project UUID;
    expected_generation BIGINT;
    duplicate_case outbound_canonical_reorg_cases%ROWTYPE;
BEGIN
    IF NEW.status <> 'open' OR NEW.reappeared_at IS NOT NULL OR
       NEW.operator_attention_at IS NOT NULL OR NEW.resolved_at IS NOT NULL THEN
        RAISE EXCEPTION 'new outbound canonical reorg case must start open'
            USING ERRCODE = '23514';
    END IF;

    SELECT withdrawal.status, withdrawal.chain_transaction_id, withdrawal.tx_hash
      INTO withdrawal_status, withdrawal_transaction_id, withdrawal_tx_hash
      FROM withdrawals withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id
       AND withdrawal.project_id = NEW.project_id
       AND withdrawal.blockchain_id = NEW.blockchain_id
       AND withdrawal.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR withdrawal_status IS DISTINCT FROM NEW.former_withdrawal_status OR
       withdrawal_tx_hash IS DISTINCT FROM NEW.tx_hash OR NOT (
           withdrawal_transaction_id IS NOT DISTINCT FROM NEW.chain_transaction_id OR
           (NEW.former_withdrawal_status = 'broadcast' AND withdrawal_transaction_id IS NULL)
       ) THEN
        RAISE EXCEPTION 'canonical reorg case must preserve the exact linked withdrawal evidence'
            USING ERRCODE = '23514';
    END IF;

    SELECT transaction.tx_hash, transaction.state
      INTO transaction_hash, transaction_state
      FROM chain_transactions transaction
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR transaction_hash IS DISTINCT FROM NEW.tx_hash OR transaction_state <> 'reverted' THEN
        RAISE EXCEPTION 'canonical reorg case requires its exact reverted chain transaction'
            USING ERRCODE = '23514';
    END IF;

    -- The protocol is read but not tested against a literal. The nonce comparison
    -- below carries the family rule already: the intent table CHECKs that an
    -- allocation exists exactly on 'evm', so equality with the intent's own value
    -- admits an EVM case only with its allocation and a non-EVM case only with
    -- NULL. Naming 'evm' here as well is what kept every other protocol out.
    SELECT intent.protocol, intent.tx_hash, intent.evm_nonce_allocation_id
      INTO intent_protocol, intent_tx_hash, intent_nonce_id
      FROM signed_transaction_intents intent
     WHERE intent.id = NEW.signed_transaction_intent_id
       AND intent.withdrawal_id = NEW.withdrawal_id
       AND intent.project_id = NEW.project_id
       AND intent.blockchain_id = NEW.blockchain_id
       AND intent.chain_asset_id = NEW.chain_asset_id;
    IF NOT FOUND OR intent_tx_hash IS DISTINCT FROM NEW.tx_hash OR
       intent_nonce_id IS DISTINCT FROM NEW.evm_nonce_allocation_id THEN
        RAISE EXCEPTION
            'canonical reorg case requires the exact signed % intent and its nonce evidence',
            COALESCE(intent_protocol, 'unknown')
            USING ERRCODE = '23514';
    END IF;

    IF NEW.evm_nonce_allocation_id IS NOT NULL AND NOT EXISTS (
        SELECT 1
          FROM evm_nonce_allocations allocation
         WHERE allocation.id = NEW.evm_nonce_allocation_id
           AND allocation.withdrawal_id = NEW.withdrawal_id
           AND allocation.blockchain_id = NEW.blockchain_id
    ) THEN
        RAISE EXCEPTION 'canonical reorg nonce evidence does not match the withdrawal'
            USING ERRCODE = '23514';
    END IF;

    SELECT block.position, block.block_hash
      INTO block_position, block_hash
      FROM chain_blocks block
     WHERE block.id = NEW.former_inclusion_block_id
       AND block.blockchain_id = NEW.blockchain_id
       AND block.status IN ('canonical', 'orphaned');
    IF NOT FOUND OR block_position IS DISTINCT FROM NEW.former_inclusion_position OR
       block_hash IS DISTINCT FROM NEW.former_inclusion_block_hash THEN
        RAISE EXCEPTION 'canonical reorg former inclusion coordinates do not match the retained block'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.audit_event_id IS NOT NULL THEN
        SELECT audit.project_id INTO audit_project
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND OR audit_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'canonical reorg audit event must belong to the withdrawal project'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT * INTO duplicate_case
      FROM outbound_canonical_reorg_cases existing
     WHERE existing.withdrawal_id = NEW.withdrawal_id
       AND existing.generation = NEW.generation;
    IF FOUND THEN
        IF duplicate_case.project_id IS DISTINCT FROM NEW.project_id OR
           duplicate_case.blockchain_id IS DISTINCT FROM NEW.blockchain_id OR
           duplicate_case.chain_asset_id IS DISTINCT FROM NEW.chain_asset_id OR
           duplicate_case.chain_transaction_id IS DISTINCT FROM NEW.chain_transaction_id OR
           duplicate_case.signed_transaction_intent_id IS DISTINCT FROM NEW.signed_transaction_intent_id OR
           duplicate_case.evm_nonce_allocation_id IS DISTINCT FROM NEW.evm_nonce_allocation_id OR
           duplicate_case.generation IS DISTINCT FROM NEW.generation OR
           duplicate_case.tx_hash IS DISTINCT FROM NEW.tx_hash OR
           duplicate_case.former_withdrawal_status IS DISTINCT FROM NEW.former_withdrawal_status OR
           duplicate_case.former_transaction_state IS DISTINCT FROM NEW.former_transaction_state OR
           duplicate_case.former_inclusion_block_id IS DISTINCT FROM NEW.former_inclusion_block_id OR
           duplicate_case.former_inclusion_position IS DISTINCT FROM NEW.former_inclusion_position OR
           duplicate_case.reason_code IS DISTINCT FROM NEW.reason_code THEN
            RAISE EXCEPTION 'canonical reorg generation replay conflicts with different evidence'
                USING ERRCODE = '23505';
        END IF;
        RETURN NEW;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_cases existing
         WHERE existing.withdrawal_id = NEW.withdrawal_id
           AND existing.status <> 'resolved'
    ) THEN
        RAISE EXCEPTION 'withdrawal already has an unresolved canonical reorg case'
            USING ERRCODE = '55000';
    END IF;

    SELECT COALESCE(MAX(existing.generation), 0) + 1
      INTO expected_generation
      FROM outbound_canonical_reorg_cases existing
     WHERE existing.withdrawal_id = NEW.withdrawal_id;
    IF NEW.generation IS DISTINCT FROM expected_generation THEN
        RAISE EXCEPTION 'canonical reorg generation must increment exactly once'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER outbound_canonical_reorg_cases_insert_guard
BEFORE INSERT ON outbound_canonical_reorg_cases
FOR EACH ROW EXECUTE FUNCTION validate_new_outbound_canonical_reorg_case();

CREATE FUNCTION protect_outbound_canonical_reorg_case()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound canonical reorg cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.chain_transaction_id IS DISTINCT FROM OLD.chain_transaction_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.evm_nonce_allocation_id IS DISTINCT FROM OLD.evm_nonce_allocation_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
       NEW.former_withdrawal_status IS DISTINCT FROM OLD.former_withdrawal_status OR
       NEW.former_transaction_state IS DISTINCT FROM OLD.former_transaction_state OR
       NEW.former_inclusion_block_id IS DISTINCT FROM OLD.former_inclusion_block_id OR
       NEW.former_inclusion_position IS DISTINCT FROM OLD.former_inclusion_position OR
       NEW.former_inclusion_block_hash IS DISTINCT FROM OLD.former_inclusion_block_hash OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.audit_event_id IS DISTINCT FROM OLD.audit_event_id OR
       NEW.detected_at IS DISTINCT FROM OLD.detected_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbound canonical reorg identity and evidence are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'resolved' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'resolved outbound canonical reorg cases are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'canonical reorg case updates require a lifecycle transition'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'open' AND NEW.status IN ('reappeared', 'operator_attention')) OR
        (OLD.status = 'reappeared' AND NEW.status IN ('operator_attention', 'resolved'))
    ) THEN
        RAISE EXCEPTION 'invalid outbound canonical reorg status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'open' AND NEW.status = 'reappeared' AND NOT EXISTS (
        SELECT 1
          FROM chain_transactions transaction
          JOIN chain_blocks block
            ON block.id = transaction.inclusion_block_id
           AND block.blockchain_id = transaction.blockchain_id
           AND block.block_hash = transaction.inclusion_block_hash
         WHERE transaction.id = NEW.chain_transaction_id
           AND transaction.blockchain_id = NEW.blockchain_id
           AND transaction.tx_hash = NEW.tx_hash
           AND transaction.state = 'confirmed'
           AND transaction.succeeded IS NOT NULL
           AND block.status = 'canonical'
           AND EXISTS (
               SELECT 1
                 FROM chain_events event
                WHERE event.chain_transaction_id = transaction.id
                  AND event.blockchain_id = transaction.blockchain_id
                  AND event.block_id = block.id
                  AND event.block_hash = block.block_hash
                  AND event.status = 'canonical'
           )
           AND (
               NEW.former_withdrawal_status IN ('broadcast', 'confirming') OR
               (NEW.former_withdrawal_status = 'confirmed' AND transaction.succeeded) OR
               (NEW.former_withdrawal_status = 'failed' AND NOT transaction.succeeded)
           )
    ) THEN
        RAISE EXCEPTION 'canonical reappearance requires the exact confirmed transaction and canonical inclusion'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'reappeared' AND NEW.status = 'resolved' AND (
        (
            SELECT COUNT(*)
              FROM outbound_canonical_reorg_posting_links link
             WHERE link.case_id = NEW.id
               AND link.role = 'orphan_reversal'
        ) <> CASE NEW.former_withdrawal_status
               WHEN 'confirmed' THEN 2
               WHEN 'failed' THEN 1
               ELSE 0
             END OR
        (
            SELECT COUNT(*)
              FROM outbound_canonical_reorg_posting_links link
             WHERE link.case_id = NEW.id
               AND link.role = 'reappearance_redebit'
        ) <> CASE NEW.former_withdrawal_status
               WHEN 'confirmed' THEN 2
               WHEN 'failed' THEN 1
               ELSE 0
             END OR
        EXISTS (
            SELECT 1
              FROM outbound_canonical_reorg_posting_links orphan_link
             WHERE orphan_link.case_id = NEW.id
               AND orphan_link.role = 'orphan_reversal'
               AND NOT EXISTS (
                   SELECT 1
                     FROM outbound_canonical_reorg_posting_links redebit_link
                     JOIN project_asset_postings redebit
                       ON redebit.id = redebit_link.posting_id
                    WHERE redebit_link.case_id = NEW.id
                      AND redebit_link.role = 'reappearance_redebit'
                      AND redebit.reverses_posting_id = orphan_link.posting_id
               )
        )
    ) THEN
        RAISE EXCEPTION 'canonical reorg resolution requires complete append-only compensation evidence'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.reappeared_at IS NOT NULL AND NEW.reappeared_at IS DISTINCT FROM OLD.reappeared_at THEN
        RAISE EXCEPTION 'canonical reappearance evidence is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.operator_attention_at IS NOT NULL AND
       NEW.operator_attention_at IS DISTINCT FROM OLD.operator_attention_at THEN
        RAISE EXCEPTION 'canonical reorg operator-attention evidence is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'canonical reorg update time cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER outbound_canonical_reorg_cases_identity_guard
BEFORE UPDATE OR DELETE ON outbound_canonical_reorg_cases
FOR EACH ROW EXECUTE FUNCTION protect_outbound_canonical_reorg_case();

-- A frozen account may serve both the principal and network-fee reservation
-- (native transfer), so purpose is part of the immutable natural key.
CREATE TABLE outbound_canonical_reorg_account_fences (
    case_id UUID NOT NULL,
    project_asset_account_id UUID NOT NULL,
    project_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    chain_asset_id UUID NOT NULL,
    purpose VARCHAR(16) NOT NULL CHECK (purpose IN ('principal', 'network_fee')),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (case_id, project_asset_account_id, purpose),
    CONSTRAINT uq_outbound_canonical_reorg_account_fence_purpose
        UNIQUE (case_id, purpose),
    CONSTRAINT fk_outbound_canonical_reorg_account_fence_case
        FOREIGN KEY (case_id, project_id, blockchain_id)
        REFERENCES outbound_canonical_reorg_cases(id, project_id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_outbound_canonical_reorg_account_fence_account
        FOREIGN KEY (project_asset_account_id, project_id, blockchain_id, chain_asset_id)
        REFERENCES project_asset_accounts(id, project_id, blockchain_id, chain_asset_id)
        ON DELETE RESTRICT
);

CREATE INDEX idx_outbound_canonical_reorg_account_fences_owner
    ON outbound_canonical_reorg_account_fences (
        project_asset_account_id, case_id, purpose
    );

CREATE FUNCTION validate_new_outbound_canonical_reorg_account_fence()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    case_status VARCHAR(32);
    account_status VARCHAR(16);
    account_reason VARCHAR(100);
BEGIN
    SELECT reorg.status
      INTO case_status
      FROM outbound_canonical_reorg_cases reorg
     WHERE reorg.id = NEW.case_id
       AND reorg.project_id = NEW.project_id
       AND reorg.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'account fence requires an unresolved canonical reorg case'
            USING ERRCODE = '23514';
    END IF;

    SELECT account.status, account.status_reason_code
      INTO account_status, account_reason
      FROM project_asset_accounts account
     WHERE account.id = NEW.project_asset_account_id
       AND account.project_id = NEW.project_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'frozen' OR
       account_reason IS DISTINCT FROM 'outbound_canonical_reorg' THEN
        RAISE EXCEPTION 'canonical reorg account fence requires its matching fail-closed frozen account'
            USING ERRCODE = '23514';
    END IF;

    IF NOT EXISTS (
        SELECT 1
          FROM withdrawal_reservations reservation
          JOIN outbound_canonical_reorg_cases reorg
            ON reorg.id = NEW.case_id
           AND reorg.withdrawal_id = reservation.withdrawal_id
         WHERE reservation.project_asset_account_id = NEW.project_asset_account_id
           AND reservation.project_id = NEW.project_id
           AND reservation.blockchain_id = NEW.blockchain_id
           AND reservation.chain_asset_id = NEW.chain_asset_id
           AND reservation.purpose = NEW.purpose
    ) THEN
        RAISE EXCEPTION 'canonical reorg account fence must own a withdrawal reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER outbound_canonical_reorg_account_fences_insert_guard
BEFORE INSERT ON outbound_canonical_reorg_account_fences
FOR EACH ROW EXECUTE FUNCTION validate_new_outbound_canonical_reorg_account_fence();

-- The posting ledger remains append-only. These links identify which exact
-- reversal undid a terminal settlement and which exact reversal-of-reversal
-- re-debited it after the same signed transaction became canonical again.
CREATE TABLE outbound_canonical_reorg_posting_links (
    case_id UUID NOT NULL REFERENCES outbound_canonical_reorg_cases(id) ON DELETE RESTRICT,
    posting_id UUID NOT NULL REFERENCES project_asset_postings(id) ON DELETE RESTRICT,
    role VARCHAR(32) NOT NULL CHECK (role IN (
        'orphan_reversal', 'reappearance_redebit'
    )),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (case_id, posting_id, role),
    CONSTRAINT uq_outbound_canonical_reorg_posting_link UNIQUE (posting_id)
);

CREATE INDEX idx_outbound_canonical_reorg_posting_links_case
    ON outbound_canonical_reorg_posting_links (case_id, role, created_at, posting_id);

CREATE FUNCTION validate_new_outbound_canonical_reorg_posting_link()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    case_status VARCHAR(32);
    case_withdrawal UUID;
    case_project UUID;
    case_blockchain UUID;
    posting_project UUID;
    posting_blockchain UUID;
    posting_account UUID;
    posting_direction VARCHAR(8);
    posting_role VARCHAR(32);
    posting_source VARCHAR(32);
    reversed_posting_id UUID;
    original_withdrawal UUID;
    original_account UUID;
    original_role VARCHAR(32);
BEGIN
    SELECT reorg.status, reorg.withdrawal_id, reorg.project_id, reorg.blockchain_id
      INTO case_status, case_withdrawal, case_project, case_blockchain
      FROM outbound_canonical_reorg_cases reorg
     WHERE reorg.id = NEW.case_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'posting link requires an unresolved canonical reorg case'
            USING ERRCODE = '23514';
    END IF;

    SELECT posting.project_id, posting.blockchain_id, posting.project_asset_account_id,
           posting.direction, posting.role, posting.source_type, posting.reverses_posting_id
      INTO posting_project, posting_blockchain, posting_account,
           posting_direction, posting_role, posting_source, reversed_posting_id
      FROM project_asset_postings posting
     WHERE posting.id = NEW.posting_id;
    IF NOT FOUND OR posting_project IS DISTINCT FROM case_project OR
       posting_blockchain IS DISTINCT FROM case_blockchain OR
       posting_role <> 'reversal' OR posting_source <> 'reversal' OR
       reversed_posting_id IS NULL THEN
        RAISE EXCEPTION 'canonical reorg posting link requires a matching append-only reversal posting'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.role = 'orphan_reversal' THEN
        IF case_status <> 'open' OR posting_direction <> 'credit' THEN
            RAISE EXCEPTION 'orphan reversal link requires an open case and an exact credit reversal'
                USING ERRCODE = '23514';
        END IF;
        WITH RECURSIVE posting_chain AS (
            SELECT posting.id, posting.reverses_posting_id, posting.withdrawal_id,
                   posting.project_asset_account_id, posting.project_id,
                   posting.blockchain_id, posting.role, posting.source_type
              FROM project_asset_postings posting
             WHERE posting.id = reversed_posting_id
            UNION ALL
            SELECT parent.id, parent.reverses_posting_id, parent.withdrawal_id,
                   parent.project_asset_account_id, parent.project_id,
                   parent.blockchain_id, parent.role, parent.source_type
              FROM project_asset_postings parent
              JOIN posting_chain child ON child.reverses_posting_id = parent.id
        )
        SELECT root.withdrawal_id, root.project_asset_account_id, root.role
          INTO original_withdrawal, original_account, original_role
          FROM posting_chain root
         WHERE root.reverses_posting_id IS NULL
           AND root.source_type = 'withdrawal_settlement'
           AND root.role IN ('principal', 'network_fee')
           AND root.project_id = case_project
           AND root.blockchain_id = case_blockchain;
        IF NOT FOUND OR original_withdrawal IS DISTINCT FROM case_withdrawal OR
           original_account IS DISTINCT FROM posting_account OR NOT EXISTS (
               SELECT 1
                 FROM outbound_canonical_reorg_account_fences fence
                WHERE fence.case_id = NEW.case_id
                  AND fence.project_asset_account_id = posting_account
                  AND fence.purpose = original_role
           ) THEN
            RAISE EXCEPTION 'orphan reversal must invert this withdrawal settlement on its fenced account'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        IF case_status <> 'reappeared' OR posting_direction <> 'debit' OR NOT EXISTS (
            SELECT 1
              FROM outbound_canonical_reorg_posting_links orphan_link
             WHERE orphan_link.case_id = NEW.case_id
               AND orphan_link.posting_id = reversed_posting_id
               AND orphan_link.role = 'orphan_reversal'
        ) THEN
            RAISE EXCEPTION 'reappearance re-debit must reverse this case''s exact orphan reversal'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER outbound_canonical_reorg_posting_links_insert_guard
BEFORE INSERT ON outbound_canonical_reorg_posting_links
FOR EACH ROW EXECUTE FUNCTION validate_new_outbound_canonical_reorg_posting_link();

CREATE FUNCTION reject_outbound_canonical_reorg_link_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'outbound canonical reorg ownership links are append-only'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER outbound_canonical_reorg_account_fences_append_only
BEFORE UPDATE OR DELETE ON outbound_canonical_reorg_account_fences
FOR EACH ROW EXECUTE FUNCTION reject_outbound_canonical_reorg_link_mutation();
CREATE TRIGGER outbound_canonical_reorg_posting_links_append_only
BEFORE UPDATE OR DELETE ON outbound_canonical_reorg_posting_links
FOR EACH ROW EXECUTE FUNCTION reject_outbound_canonical_reorg_link_mutation();

-- Both sides of account ownership are checked at commit. Projectors may freeze
-- an account, append its links, resolve a case, and unfreeze in any order inside
-- one transaction, but no committed unresolved case can expose spendable funds.
CREATE FUNCTION validate_outbound_canonical_reorg_account_state()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    current_status VARCHAR(16);
    current_reason VARCHAR(100);
BEGIN
    SELECT status, status_reason_code
      INTO current_status, current_reason
      FROM project_asset_accounts
     WHERE id = NEW.id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN outbound_canonical_reorg_cases reorg ON reorg.id = fence.case_id
         WHERE fence.project_asset_account_id = NEW.id
           AND reorg.status <> 'resolved'
    ) AND (
        current_status <> 'frozen' OR
        current_reason IS DISTINCT FROM 'outbound_canonical_reorg'
    ) THEN
        RAISE EXCEPTION 'account with an unresolved canonical reorg owner must remain fail-closed frozen'
            USING ERRCODE = '55000';
    END IF;
    IF current_status = 'frozen' AND
       current_reason = 'outbound_canonical_reorg' AND NOT EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN outbound_canonical_reorg_cases reorg ON reorg.id = fence.case_id
         WHERE fence.project_asset_account_id = NEW.id
           AND reorg.status <> 'resolved'
    ) THEN
        RAISE EXCEPTION 'canonical reorg account freeze requires an unresolved ownership link'
            USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER project_asset_accounts_canonical_reorg_fence_guard
AFTER INSERT OR UPDATE ON project_asset_accounts
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION validate_outbound_canonical_reorg_account_state();

CREATE FUNCTION validate_outbound_canonical_reorg_case_fences()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    current_status VARCHAR(32);
BEGIN
    SELECT status INTO current_status
      FROM outbound_canonical_reorg_cases
     WHERE id = NEW.id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    IF current_status <> 'resolved' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM outbound_canonical_reorg_account_fences fence
             WHERE fence.case_id = NEW.id
        ) OR EXISTS (
            SELECT 1
              FROM withdrawal_reservations reservation
             WHERE reservation.withdrawal_id = NEW.withdrawal_id
               AND NOT EXISTS (
                   SELECT 1
                     FROM outbound_canonical_reorg_account_fences fence
                    WHERE fence.case_id = NEW.id
                      AND fence.project_asset_account_id = reservation.project_asset_account_id
                      AND fence.purpose = reservation.purpose
               )
        ) THEN
            RAISE EXCEPTION 'unresolved canonical reorg case must fence every reservation account'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN project_asset_accounts account ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND (
               EXISTS (
                   SELECT 1
                     FROM outbound_canonical_reorg_cases owner
                     JOIN outbound_canonical_reorg_account_fences owner_fence
                       ON owner_fence.case_id = owner.id
                    WHERE owner_fence.project_asset_account_id = fence.project_asset_account_id
                      AND owner.status <> 'resolved'
               )
               AND (
                   account.status <> 'frozen' OR
                   account.status_reason_code IS DISTINCT FROM 'outbound_canonical_reorg'
               )
           )
    ) THEN
        RAISE EXCEPTION 'canonical reorg case account ownership and frozen state diverged'
            USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER outbound_canonical_reorg_cases_fence_guard
AFTER INSERT OR UPDATE ON outbound_canonical_reorg_cases
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION validate_outbound_canonical_reorg_case_fences();

COMMENT ON TABLE outbound_canonical_reorg_cases IS
    'Durable fail-closed overlay for an exact signed EVM withdrawal orphaned by a canonical reorg.';
COMMENT ON TABLE outbound_canonical_reorg_account_fences IS
    'Append-only ownership of existing frozen project asset accounts by unresolved canonical reorg cases.';
COMMENT ON TABLE outbound_canonical_reorg_posting_links IS
    'Append-only semantic links for settlement reversal and reversal-of-reversal re-debit chains.';

COMMIT;
