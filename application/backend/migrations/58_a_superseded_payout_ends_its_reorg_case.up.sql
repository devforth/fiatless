BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- A reorg case whose payout no longer waits on its transaction is resolved as superseded, never reappeared:
-- it names why and whose audit row closed it, and it must thaw the accounts only it froze.
ALTER TABLE public.outbound_canonical_reorg_cases
    ADD COLUMN superseded_reason_code character varying(64),
    ADD COLUMN superseded_audit_event_id uuid;

ALTER TABLE public.outbound_canonical_reorg_cases
    ADD CONSTRAINT outbound_canonical_reorg_cases_superseded_audit_event_id_fkey
        FOREIGN KEY (superseded_audit_event_id) REFERENCES public.audit_events(id) ON DELETE RESTRICT;

ALTER TABLE public.outbound_canonical_reorg_cases
    DROP CONSTRAINT ck_outbound_canonical_reorg_case_lifecycle;

ALTER TABLE public.outbound_canonical_reorg_cases
    ADD CONSTRAINT ck_outbound_canonical_reorg_case_lifecycle CHECK (
        (superseded_reason_code IS NULL AND superseded_audit_event_id IS NULL AND (
            (status = 'open' AND reappeared_at IS NULL AND operator_attention_at IS NULL AND resolved_at IS NULL) OR
            (status = 'reappeared' AND reappeared_at IS NOT NULL AND operator_attention_at IS NULL
                AND resolved_at IS NULL) OR
            (status = 'operator_attention' AND operator_attention_at IS NOT NULL AND resolved_at IS NULL) OR
            (status = 'resolved' AND resolved_at IS NOT NULL AND reappeared_at IS NOT NULL
                AND operator_attention_at IS NULL)))
        OR (status = 'resolved' AND resolved_at IS NOT NULL AND reappeared_at IS NULL
            AND superseded_reason_code IS NOT NULL AND superseded_reason_code ~ '^[a-z][a-z0-9_]*$'
            AND superseded_audit_event_id IS NOT NULL)
    );

CREATE OR REPLACE FUNCTION public.protect_outbound_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    expected_compensations BIGINT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound canonical reorg cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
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
        (OLD.status = 'reappeared' AND NEW.status IN ('operator_attention', 'resolved')) OR
        (OLD.status IN ('open', 'operator_attention') AND NEW.status = 'resolved' AND
         NEW.superseded_reason_code IS NOT NULL)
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
    IF OLD.status = 'reappeared' AND NEW.status = 'resolved' THEN
        -- Counted, not assumed. Two is what a native transfer settles; an SPL
        -- payment that opened a token account settles three, and a failed one
        -- settles only its fee. The roots are immutable and there is one set per
        -- withdrawal, so this is the exact number of debits to undo and redo.
        SELECT count(*) INTO expected_compensations
          FROM project_asset_postings root
         WHERE root.withdrawal_id = NEW.withdrawal_id
           AND root.source_type = 'withdrawal_settlement';
        IF (
            (
                SELECT count(*)
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'orphan_reversal'
            ) <> expected_compensations OR
            (
                SELECT count(*)
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'reappearance_redebit'
            ) <> expected_compensations OR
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
    END IF;
    -- Superseded. A settled payout's reversal credits would turn spendable while its bytes can still land.
    IF OLD.status IN ('open', 'operator_attention') AND NEW.status = 'resolved' THEN
        IF NEW.former_withdrawal_status NOT IN ('broadcast', 'confirming') THEN
            RAISE EXCEPTION 'a settled payout''s reorg case ends only when its transaction confirms again'
                USING ERRCODE = '23514';
        END IF;
        IF NOT EXISTS (
            SELECT 1
              FROM chain_transactions transaction
             WHERE transaction.id = NEW.chain_transaction_id
               AND transaction.blockchain_id = NEW.blockchain_id
               AND transaction.state = 'reverted'
        ) THEN
            RAISE EXCEPTION 'a reorg case whose transaction is back on chain ends by its reappearance'
                USING ERRCODE = '23514';
        END IF;
        -- While the nonce is free the exact bytes can still land; EVM settlement would trip over them.
        IF NEW.evm_nonce_allocation_id IS NOT NULL AND NOT EXISTS (
            SELECT 1
              FROM evm_nonce_allocations allocation
             WHERE allocation.id = NEW.evm_nonce_allocation_id
               AND allocation.status = 'replaced'
        ) THEN
            RAISE EXCEPTION 'an EVM reorg case is superseded only once its nonce is proven taken'
                USING ERRCODE = '23514';
        END IF;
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

CREATE OR REPLACE FUNCTION public.validate_outbound_canonical_reorg_case_fences() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    current_status VARCHAR(32);
    case_generation BIGINT;
BEGIN
    SELECT status INTO current_status
      FROM outbound_canonical_reorg_cases
     WHERE id = NEW.id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    SELECT intent.signing_generation INTO case_generation
      FROM signed_transaction_intents intent
     WHERE intent.id = NEW.signed_transaction_intent_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'canonical reorg case lost the signed intent it names'
            USING ERRCODE = '55000';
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
               AND reservation.generation = case_generation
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

    -- A closed case leaves no freeze behind that no open case owns: that freeze would stop the network for good.
    IF current_status = 'resolved' AND EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN project_asset_accounts account ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND account.status = 'frozen'
           AND account.status_reason_code = 'outbound_canonical_reorg'
           AND NOT EXISTS (
               SELECT 1
                 FROM outbound_canonical_reorg_account_fences owner_fence
                 JOIN outbound_canonical_reorg_cases owner ON owner.id = owner_fence.case_id
                WHERE owner_fence.project_asset_account_id = fence.project_asset_account_id
                  AND owner.status <> 'resolved'
           )
    ) THEN
        RAISE EXCEPTION 'a resolved canonical reorg case must thaw the accounts only it froze'
            USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$$;

COMMIT;
