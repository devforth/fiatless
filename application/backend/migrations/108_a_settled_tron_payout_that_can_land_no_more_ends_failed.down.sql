BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback: a settled payout's case ends only when its transaction confirms again; version 79's guards.
-- The lock and the evidence guard are the previous head's.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items,
           public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_native_plans,
           public.evm_sweep_erc20_plans,
           public.evm_sweep_erc20_plan_legs,
           public.evm_sweep_balance_observations,
           public.evm_sweep_erc20_balance_observations,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_transaction_links,
           public.evm_sweep_fee_settlements
    IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.market_rate_provider_polls, public.market_rate_observations,
           public.market_rate_source_states
    IN ACCESS EXCLUSIVE MODE;

DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    unchanged public.withdrawals;
    outcome_changed BOOLEAN := FALSE;
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.source IS DISTINCT FROM OLD.source OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.destination_type IS DISTINCT FROM OLD.destination_type OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.destination_tag IS DISTINCT FROM OLD.destination_tag OR
       NEW.destination_memo IS DISTINCT FROM OLD.destination_memo OR
       NEW.fee_policy IS DISTINCT FROM OLD.fee_policy OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('confirmed', 'failed') AND NEW.status IN ('confirmed', 'failed') AND
       NEW.status <> OLD.status AND
       (NEW.status = 'confirmed' OR NEW.failure_code = 'protocol_execution_failed') THEN
        unchanged := NEW;
        unchanged.status := OLD.status;
        unchanged.failure_code := OLD.failure_code;
        unchanged.failure_message := OLD.failure_message;
        unchanged.failure_retryable := OLD.failure_retryable;
        unchanged.completed_at := OLD.completed_at;
        unchanged.updated_at := OLD.updated_at;
        outcome_changed := unchanged IS NOT DISTINCT FROM OLD AND EXISTS (
            SELECT 1
              FROM public.outbound_canonical_reorg_cases AS reorg
              JOIN public.chain_transactions AS landed
                ON landed.id = reorg.chain_transaction_id
               AND landed.blockchain_id = reorg.blockchain_id
             WHERE reorg.withdrawal_id = OLD.id
               AND reorg.status IN ('open', 'reappeared')
               AND landed.state = 'confirmed'
               AND public.withdrawal_transaction_outcome(OLD.id, landed.id) = (NEW.status = 'confirmed'));
    END IF;

    IF OLD.status IN ('confirmed', 'failed', 'cancelled') AND NEW IS DISTINCT FROM OLD AND
       NOT outcome_changed THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed')) OR
        -- Version 31: every account-model family proves its own absence. The
        -- three read different sidecars and are exclusive by construction, each
        -- requiring an intent of its own family.
        (OLD.status = 'broadcast' AND NEW.status = 'queued' AND (
         public.xrpl_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.solana_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.tron_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id))) OR
        -- A queued XRPL withdrawal may follow its own transaction onto the
        -- chain, and only the exact hash it signed.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.signed_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.tx_hash
                -- Migration 68's guard, reproduced. A reverted row is not a
                -- landing; dropping this here would silently widen the XRPL
                -- lane while adding the Bitcoin one.
                AND landed.state <> 'reverted'
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.protocol = 'xrpl'
                AND signed.tx_hash = NEW.tx_hash)) OR
        -- And so may a queued Bitcoin withdrawal, over any of its own intents:
        -- they all spend one reservation, so they name one payment.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.bitcoin_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.txid
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.txid = NEW.tx_hash
                AND landed.state <> 'reverted')) OR
        outcome_changed
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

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
           AND root.source_type = 'withdrawal_settlement'
           AND (NEW.former_withdrawal_status <> 'failed' OR root.role = 'network_fee');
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
        IF NEW.former_withdrawal_status IN ('confirmed', 'failed') AND NOT EXISTS (
            SELECT 1
              FROM withdrawals withdrawal
              JOIN chain_transactions transaction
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
    IF OLD.status IN ('open', 'operator_attention') AND NEW.status = 'resolved' THEN
        IF NEW.former_withdrawal_status IN ('confirmed', 'failed') AND EXISTS (
            SELECT 1
              FROM chain_transactions transaction
             WHERE transaction.id = NEW.chain_transaction_id
               AND transaction.blockchain_id = NEW.blockchain_id
               AND transaction.state <> 'reverted'
               AND public.withdrawal_transaction_outcome(NEW.withdrawal_id, transaction.id)
                   <> (NEW.former_withdrawal_status = 'confirmed')
        ) THEN
            -- Its bytes landed the other way and can land no more: the payout keeps what it settled.
            IF EXISTS (
                SELECT 1
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'orphan_reversal'
                   AND NOT EXISTS (
                       SELECT 1
                         FROM project_asset_postings redebit
                        WHERE redebit.reverses_posting_id = link.posting_id
                   )
            ) THEN
                RAISE EXCEPTION 'a settled payout''s case ends by hand only once its reversed settlement is re-debited'
                    USING ERRCODE = '23514';
            END IF;
        ELSE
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

COMMIT;
