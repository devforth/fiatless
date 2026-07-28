BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 64 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Refuse the rollback while a non-EVM case exists.
--
-- Restoring the EVM-only shape would have to delete those rows to satisfy the
-- NOT NULL and the narrower hash CHECK, and each one is an open fence over a
-- ledger debit for a payment that left the chain. Resolve them first.
DO $guard$
DECLARE
    stranded BIGINT;
BEGIN
    SELECT count(*) INTO stranded
      FROM public.outbound_canonical_reorg_cases
     WHERE evm_nonce_allocation_id IS NULL
        OR tx_hash !~ '^0x[0-9a-f]{64}$';
    IF stranded > 0 THEN
        RAISE EXCEPTION
            'migration 64 rollback would strand % non-EVM canonical reorg case(s); resolve them first',
            stranded
            USING ERRCODE = '55000';
    END IF;
END;
$guard$;

ALTER TABLE public.outbound_canonical_reorg_cases
    DROP CONSTRAINT IF EXISTS outbound_canonical_reorg_cases_tx_hash_check;
ALTER TABLE public.outbound_canonical_reorg_cases
    ADD CONSTRAINT outbound_canonical_reorg_cases_tx_hash_check CHECK (
        tx_hash ~ '^0x[0-9a-f]{64}$'
    );
ALTER TABLE public.outbound_canonical_reorg_cases
    ALTER COLUMN evm_nonce_allocation_id SET NOT NULL;

CREATE OR REPLACE FUNCTION public.validate_new_outbound_canonical_reorg_case()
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

    SELECT intent.protocol, intent.tx_hash, intent.evm_nonce_allocation_id
      INTO intent_protocol, intent_tx_hash, intent_nonce_id
      FROM signed_transaction_intents intent
     WHERE intent.id = NEW.signed_transaction_intent_id
       AND intent.withdrawal_id = NEW.withdrawal_id
       AND intent.project_id = NEW.project_id
       AND intent.blockchain_id = NEW.blockchain_id
       AND intent.chain_asset_id = NEW.chain_asset_id;
    IF NOT FOUND OR intent_protocol <> 'evm' OR intent_tx_hash IS DISTINCT FROM NEW.tx_hash OR
       intent_nonce_id IS DISTINCT FROM NEW.evm_nonce_allocation_id THEN
        RAISE EXCEPTION 'canonical reorg case requires its exact signed EVM intent and nonce evidence'
            USING ERRCODE = '23514';
    END IF;

    IF NOT EXISTS (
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

COMMIT;
