-- Rule: a reorg case opens open, with its payout's exact evidence, reverted transaction, signed intent and audit
--   event, one unresolved case per payout and one generation more than the last.
-- Mechanism: row lock on the payout, before the insert.
-- Without it: a reorg could be compensated twice, or on evidence that does not match the payout.
CREATE OR REPLACE FUNCTION public.validate_new_outbound_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    withdrawal_status text;
    withdrawal_transaction_id UUID;
    withdrawal_tx_hash TEXT;
    transaction_hash TEXT;
    transaction_state text;
    intent_protocol text;
    intent_tx_hash TEXT;
    block_position BIGINT;
    block_hash TEXT;
    expected_generation BIGINT;
    duplicate_case public.outbound_canonical_reorg_cases%ROWTYPE;
BEGIN
    IF NEW.status <> 'open' OR NEW.reappeared_at IS NOT NULL OR NEW.resolved_at IS NOT NULL THEN
        RAISE EXCEPTION 'new outbound canonical reorg case must start open'
            USING ERRCODE = '23514';
    END IF;

    SELECT withdrawal.status, withdrawal.chain_transaction_id, withdrawal.tx_hash
      INTO withdrawal_status, withdrawal_transaction_id, withdrawal_tx_hash
      FROM public.withdrawals withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id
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
      FROM public.chain_transactions transaction
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR transaction_hash IS DISTINCT FROM NEW.tx_hash OR transaction_state <> 'reverted' THEN
        RAISE EXCEPTION 'canonical reorg case requires its exact reverted chain transaction'
            USING ERRCODE = '23514';
    END IF;

    -- The protocol is read for the message alone: an EVM case reads its nonce through this intent.
    SELECT intent.protocol, intent.tx_hash
      INTO intent_protocol, intent_tx_hash
      FROM public.signed_transaction_intents intent
     WHERE intent.id = NEW.signed_transaction_intent_id
       AND intent.withdrawal_id = NEW.withdrawal_id
       AND intent.blockchain_id = NEW.blockchain_id
       AND intent.chain_asset_id = NEW.chain_asset_id;
    IF NOT FOUND OR intent_tx_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION
            'canonical reorg case requires the exact signed % intent',
            COALESCE(intent_protocol, 'unknown')
            USING ERRCODE = '23514';
    END IF;

    SELECT block.position, block.block_hash
      INTO block_position, block_hash
      FROM public.chain_blocks block
     WHERE block.id = NEW.former_inclusion_block_id
       AND block.blockchain_id = NEW.blockchain_id
       AND block.status IN ('canonical', 'orphaned');
    IF NOT FOUND OR block_position IS DISTINCT FROM NEW.former_inclusion_position OR
       block_hash IS DISTINCT FROM NEW.former_inclusion_block_hash THEN
        RAISE EXCEPTION 'canonical reorg former inclusion coordinates do not match the retained block'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.audit_event_id IS NOT NULL THEN
        PERFORM 1
          FROM public.audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'canonical reorg audit event does not exist'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT * INTO duplicate_case
      FROM public.outbound_canonical_reorg_cases existing
     WHERE existing.withdrawal_id = NEW.withdrawal_id
       AND existing.generation = NEW.generation;
    IF FOUND THEN
        IF duplicate_case.blockchain_id IS DISTINCT FROM NEW.blockchain_id OR
           duplicate_case.chain_asset_id IS DISTINCT FROM NEW.chain_asset_id OR
           duplicate_case.chain_transaction_id IS DISTINCT FROM NEW.chain_transaction_id OR
           duplicate_case.signed_transaction_intent_id IS DISTINCT FROM NEW.signed_transaction_intent_id OR
           duplicate_case.generation IS DISTINCT FROM NEW.generation OR
           duplicate_case.tx_hash IS DISTINCT FROM NEW.tx_hash OR
           duplicate_case.former_withdrawal_status IS DISTINCT FROM NEW.former_withdrawal_status OR
           duplicate_case.former_transaction_state IS DISTINCT FROM NEW.former_transaction_state OR
           duplicate_case.former_inclusion_block_id IS DISTINCT FROM NEW.former_inclusion_block_id OR
           duplicate_case.former_inclusion_position IS DISTINCT FROM NEW.former_inclusion_position THEN
            RAISE EXCEPTION 'canonical reorg generation replay conflicts with different evidence'
                USING ERRCODE = '23505';
        END IF;
        RETURN NEW;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.outbound_canonical_reorg_cases existing
         WHERE existing.withdrawal_id = NEW.withdrawal_id
           AND existing.status <> 'resolved'
    ) THEN
        RAISE EXCEPTION 'withdrawal already has an unresolved canonical reorg case'
            USING ERRCODE = '55000';
    END IF;

    SELECT COALESCE(MAX(existing.generation), 0) + 1
      INTO expected_generation
      FROM public.outbound_canonical_reorg_cases existing
     WHERE existing.withdrawal_id = NEW.withdrawal_id;
    IF NEW.generation IS DISTINCT FROM expected_generation THEN
        RAISE EXCEPTION 'canonical reorg generation must increment exactly once'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_outbound_canonical_reorg_case() IS
    'Rule: a reorg case opens open, with its payout''s exact evidence, reverted transaction, signed intent and '
    'audit event, one unresolved case per payout and one generation more than the last. Mechanism: row lock on the '
    'payout, before the insert. Without it: a reorg could be compensated twice, or on evidence that does not match '
    'the payout.';

REVOKE ALL ON FUNCTION public.validate_new_outbound_canonical_reorg_case() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_outbound_canonical_reorg_case() TO fiatless_runtime;

-- Rule: a reorg case opens open, with its payout's exact evidence, reverted transaction, signed intent and audit
--   event, one unresolved case per payout and one generation more than the last.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_new_outbound_canonical_reorg_case.
-- Without it: a reorg could be compensated twice, or on evidence that does not match the payout.
CREATE OR REPLACE TRIGGER outbound_canonical_reorg_cases_insert_guard BEFORE INSERT ON public.outbound_canonical_reorg_cases FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_canonical_reorg_case();
COMMENT ON TRIGGER outbound_canonical_reorg_cases_insert_guard ON public.outbound_canonical_reorg_cases IS
    'Rule: a reorg case opens open, with its payout''s exact evidence, reverted transaction, signed intent and '
    'audit event, one unresolved case per payout and one generation more than the last. Mechanism: row lock: BEFORE'
    ' INSERT row trigger running validate_new_outbound_canonical_reorg_case. Without it: a reorg could be '
    'compensated twice, or on evidence that does not match the payout.';
