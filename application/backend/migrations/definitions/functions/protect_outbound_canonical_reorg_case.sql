-- Rule: a reorg case is never deleted, keeps its evidence, moves only along its lifecycle, and resolves only on
--   complete compensation, or on its transaction's reappearance or proof it can land no more.
-- Mechanism: re-check only, before the update or delete.
-- Without it: a payout a reorg took could be settled twice, or its case closed with its money unaccounted.
CREATE OR REPLACE FUNCTION public.protect_outbound_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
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
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
       NEW.former_withdrawal_status IS DISTINCT FROM OLD.former_withdrawal_status OR
       NEW.former_transaction_state IS DISTINCT FROM OLD.former_transaction_state OR
       NEW.former_inclusion_block_id IS DISTINCT FROM OLD.former_inclusion_block_id OR
       NEW.former_inclusion_position IS DISTINCT FROM OLD.former_inclusion_position OR
       NEW.former_inclusion_block_hash IS DISTINCT FROM OLD.former_inclusion_block_hash OR
       NEW.audit_event_id IS DISTINCT FROM OLD.audit_event_id OR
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
        (OLD.status = 'open' AND NEW.status = 'reappeared') OR
        (OLD.status = 'reappeared' AND NEW.status = 'resolved') OR
        (OLD.status = 'open' AND NEW.status = 'resolved' AND NEW.superseded_reason_code IS NOT NULL)
    ) THEN
        RAISE EXCEPTION 'invalid outbound canonical reorg status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'open' AND NEW.status = 'reappeared' AND NOT EXISTS (
        SELECT 1
          FROM public.chain_transactions transaction
          JOIN public.chain_blocks block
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
                 FROM public.chain_events event
                WHERE event.chain_transaction_id = transaction.id
                  AND event.blockchain_id = transaction.blockchain_id
                  AND event.block_id = block.id
                  AND event.block_hash = block.block_hash
                  AND event.status = 'canonical'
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
          FROM public.ledger_postings root
         WHERE root.withdrawal_id = NEW.withdrawal_id
           AND root.source_type = 'withdrawal_settlement'
           AND (NEW.former_withdrawal_status <> 'failed' OR root.role = 'network_fee');
        IF (
            (
                SELECT count(*)
                  FROM public.outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'orphan_reversal'
            ) <> expected_compensations OR
            (
                SELECT count(*)
                  FROM public.outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'reappearance_redebit'
            ) <> expected_compensations OR
            EXISTS (
                SELECT 1
                  FROM public.outbound_canonical_reorg_posting_links orphan_link
                 WHERE orphan_link.case_id = NEW.id
                   AND orphan_link.role = 'orphan_reversal'
                   AND NOT EXISTS (
                       SELECT 1
                         FROM public.outbound_canonical_reorg_posting_links redebit_link
                         JOIN public.ledger_postings redebit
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
        IF NEW.former_withdrawal_status IN ('confirmed', 'failed') AND NOT EXISTS (
            SELECT 1
              FROM public.withdrawals withdrawal
              JOIN public.chain_transactions transaction
                ON transaction.id = NEW.chain_transaction_id
               AND transaction.blockchain_id = NEW.blockchain_id
             WHERE withdrawal.id = NEW.withdrawal_id
               AND withdrawal.status = CASE WHEN public.withdrawal_transaction_outcome(NEW.withdrawal_id, transaction.id)
                                            THEN 'confirmed' ELSE 'failed' END
        ) THEN
            RAISE EXCEPTION 'a settled payout''s reorg case resolves only once the payout carries its transaction''s outcome'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    -- Superseded. A settled payout's reversal credits would turn spendable while its bytes can still land.
    IF OLD.status = 'open' AND NEW.status = 'resolved' THEN
        IF NEW.former_withdrawal_status IN ('confirmed', 'failed') AND EXISTS (
            SELECT 1
              FROM public.chain_transactions transaction
             WHERE transaction.id = NEW.chain_transaction_id
               AND transaction.blockchain_id = NEW.blockchain_id
               AND transaction.state <> 'reverted'
               AND public.withdrawal_transaction_outcome(NEW.withdrawal_id, transaction.id)
                   <> (NEW.former_withdrawal_status = 'confirmed')
        ) THEN
            -- Its bytes landed the other way and can land no more: the payout keeps what it settled.
            IF EXISTS (
                SELECT 1
                  FROM public.outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'orphan_reversal'
                   AND NOT EXISTS (
                       SELECT 1
                         FROM public.ledger_postings redebit
                        WHERE redebit.reverses_posting_id = link.posting_id
                   )
            ) THEN
                RAISE EXCEPTION 'a settled payout''s case ends by hand only once its reversed settlement is re-debited'
                    USING ERRCODE = '23514';
            END IF;
        ELSE
            -- A settled Tron payout's case also ends once its bytes can land no more and it is failed: its
            -- reversals stand.
            IF NEW.former_withdrawal_status NOT IN ('broadcast', 'confirming') AND NOT (
                public.tron_signed_send_is_provably_absent(NEW.withdrawal_id, NEW.blockchain_id) AND EXISTS (
                    SELECT 1 FROM public.withdrawals AS withdrawal
                     WHERE withdrawal.id = NEW.withdrawal_id AND withdrawal.status = 'failed')) THEN
                RAISE EXCEPTION 'a settled payout''s reorg case ends only when its transaction confirms again'
                    USING ERRCODE = '23514';
            END IF;
            IF NOT EXISTS (
                SELECT 1
                  FROM public.chain_transactions transaction
                 WHERE transaction.id = NEW.chain_transaction_id
                   AND transaction.blockchain_id = NEW.blockchain_id
                   AND transaction.state = 'reverted'
            ) THEN
                RAISE EXCEPTION 'a reorg case whose transaction is back on chain ends by its reappearance'
                    USING ERRCODE = '23514';
            END IF;
            -- While the nonce is free the exact bytes can still land; EVM settlement would trip over them.
            IF EXISTS (
                SELECT 1
                  FROM public.signed_transaction_intents intent
                  JOIN public.evm_nonce_allocations allocation ON allocation.id = intent.evm_nonce_allocation_id
                 WHERE intent.id = NEW.signed_transaction_intent_id
                   AND allocation.status <> 'replaced'
            ) THEN
                RAISE EXCEPTION 'an EVM reorg case is superseded only once its nonce is proven taken'
                    USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;
    IF OLD.reappeared_at IS NOT NULL AND NEW.reappeared_at IS DISTINCT FROM OLD.reappeared_at THEN
        RAISE EXCEPTION 'canonical reappearance evidence is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'canonical reorg update time cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_outbound_canonical_reorg_case() IS
    'Rule: a reorg case is never deleted, keeps its evidence, moves only along its lifecycle, and resolves only on '
    'complete compensation, or on its transaction''s reappearance or proof it can land no more. Mechanism: re-check'
    ' only, before the update or delete. Without it: a payout a reorg took could be settled twice, or its case '
    'closed with its money unaccounted.';

REVOKE ALL ON FUNCTION public.protect_outbound_canonical_reorg_case() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_outbound_canonical_reorg_case() TO fiatless_runtime;

-- Rule: a reorg case is never deleted, keeps its evidence, moves only along its lifecycle, and resolves only on
--   complete compensation, or on its transaction's reappearance or proof it can land no more.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_outbound_canonical_reorg_case.
-- Without it: a payout a reorg took could be settled twice, or its case closed with its money unaccounted.
CREATE OR REPLACE TRIGGER outbound_canonical_reorg_cases_identity_guard BEFORE DELETE OR UPDATE ON public.outbound_canonical_reorg_cases FOR EACH ROW EXECUTE FUNCTION public.protect_outbound_canonical_reorg_case();
COMMENT ON TRIGGER outbound_canonical_reorg_cases_identity_guard ON public.outbound_canonical_reorg_cases IS
    'Rule: a reorg case is never deleted, keeps its evidence, moves only along its lifecycle, and resolves only on '
    'complete compensation, or on its transaction''s reappearance or proof it can land no more. Mechanism: re-check'
    ' only: BEFORE DELETE or UPDATE row trigger running protect_outbound_canonical_reorg_case. Without it: a payout'
    ' a reorg took could be settled twice, or its case closed with its money unaccounted.';
