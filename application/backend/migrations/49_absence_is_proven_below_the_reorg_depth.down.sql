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

-- Rollback: each proof goes back to the body it replaced, verbatim, and the Tron helper goes.
-- A hold released under the new proofs stays released. The lock and the evidence guard are
-- version 33's, unchanged: the head's down is the first statement of any rollback.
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

CREATE OR REPLACE FUNCTION public.tron_sweep_expiration_has_passed(checked_intent_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.tron_sweep_transaction_intents AS sidecar
          JOIN public.chain_sync_checkpoints AS checkpoint
            ON checkpoint.blockchain_id = sidecar.blockchain_id
           AND checkpoint.stream = 'live:tron:canonical:v1'
          JOIN public.chain_blocks AS block
            ON block.id = checkpoint.last_block_id
           AND block.blockchain_id = checkpoint.blockchain_id
           AND block.status = 'canonical'
         WHERE sidecar.signed_transaction_intent_id = checked_intent_id
           -- Strictly later: a block stamped at the expiration still lets the next one carry the bytes.
           AND block.block_time > sidecar.expiration
    );
$$;

CREATE OR REPLACE FUNCTION public.tron_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.tron_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.tron_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND NOT EXISTS (
                          SELECT 1
                            FROM public.chain_sync_checkpoints AS checkpoint
                            JOIN public.chain_blocks AS block
                              ON block.id = checkpoint.last_block_id
                             AND block.blockchain_id = checkpoint.blockchain_id
                             AND block.status = 'canonical'
                           WHERE checkpoint.blockchain_id = intent.blockchain_id
                             AND checkpoint.stream = 'live:tron:canonical:v1'
                             AND block.block_time > intent.expiration
                      )
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                 JOIN public.chain_transactions AS landed
                   ON landed.blockchain_id = signed.blockchain_id
                  AND landed.tx_hash = signed.tx_hash
                  AND landed.state <> 'reverted'
                WHERE signed.withdrawal_id = checked_withdrawal_id
                  AND signed.blockchain_id = checked_blockchain_id
                  AND signed.protocol = 'tron'
           );
$$;

CREATE OR REPLACE FUNCTION public.xrpl_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.xrpl_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.xrpl_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND NOT EXISTS (
                          SELECT 1
                            FROM public.chain_sync_checkpoints AS checkpoint
                           WHERE checkpoint.blockchain_id = intent.blockchain_id
                             AND checkpoint.stream = 'live:xrpl:canonical:v1'
                             AND checkpoint.next_position > intent.last_ledger_sequence
                      )
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                 JOIN public.chain_transactions AS landed
                   ON landed.blockchain_id = signed.blockchain_id
                  AND landed.tx_hash = signed.tx_hash
                  AND landed.state <> 'reverted'
                WHERE signed.withdrawal_id = checked_withdrawal_id
                  AND signed.blockchain_id = checked_blockchain_id
                  AND signed.protocol = 'xrpl'
           );
$$;

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_leg_execution()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    has_nonce_allocation BOOLEAN;
    has_signed_intent BOOLEAN;
    expired_intent_id UUID;
    expired_intent_hash TEXT;
    intent_expiration TIMESTAMPTZ;
    allocated_nonce NUMERIC;
    has_open_reorg_case BOOLEAN;
    rejected_before_send BOOLEAN := FALSE;
    xrpl_last_ledger BIGINT;
    solana_horizon BIGINT;
    observed_height BIGINT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep leg executions cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.fee_reservation_id IS DISTINCT FROM OLD.fee_reservation_id OR
       NEW.native_plan_id IS DISTINCT FROM OLD.native_plan_id OR
       NEW.erc20_plan_id IS DISTINCT FROM OLD.erc20_plan_id OR
       NEW.erc20_plan_leg_id IS DISTINCT FROM OLD.erc20_plan_leg_id OR
       NEW.plan_generation IS DISTINCT FROM OLD.plan_generation OR
       NEW.leg_ordinal IS DISTINCT FROM OLD.leg_ordinal OR
       NEW.kind IS DISTINCT FROM OLD.kind OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep leg execution identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep leg execution updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN (
           'failed','operator_attention','cancelled','expired_unsent'
       ) AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep leg executions are immutable'
            USING ERRCODE = '55000';
    END IF;
    -- `settled` stays terminal in every ordinary sense: the single exception is
    -- a canonical reorg that has already opened its own durable case, so a
    -- settled leg can never be re-opened by application code alone.
    IF OLD.status = 'settled' AND NEW.status IS NOT DISTINCT FROM OLD.status AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep leg executions are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'settled' AND NEW.status = 'reorg_pending' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_canonical_reorg_cases AS reorg
             WHERE reorg.evm_sweep_leg_execution_id = OLD.id
               AND reorg.status = 'open'
        ) INTO has_open_reorg_case;
        IF NOT has_open_reorg_case THEN
            RAISE EXCEPTION 'a settled EVM sweep leg can only move to reorg_pending under an open reorg case'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    IF OLD.status = 'reorg_pending' AND NEW.status = 'settled' AND NOT EXISTS (
        SELECT 1
          FROM public.evm_sweep_canonical_reorg_cases AS reorg
         WHERE reorg.evm_sweep_leg_execution_id = OLD.id
           AND reorg.status = 'reappeared'
    ) THEN
        RAISE EXCEPTION 'a reorg_pending EVM sweep leg can only re-settle once its transaction reappeared'
            USING ERRCODE = '55000';
    END IF;
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_sweep_nonce_allocations AS allocation
         WHERE allocation.evm_sweep_leg_execution_id = OLD.id
           AND allocation.nonce IS NOT NULL
    ) INTO has_nonce_allocation;
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_sweep_signed_transaction_intents AS intent
         WHERE intent.evm_sweep_leg_execution_id = OLD.id
    ) INTO has_signed_intent;
    IF (has_nonce_allocation OR has_signed_intent) AND
       OLD.status = 'signing' AND (
        NEW.status IN ('failed','cancelled') OR
        (
            NEW.status = 'signing' AND (
                NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
                NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
                NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
                NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
                NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at
            )
        )
    ) THEN
        RAISE EXCEPTION 'committed sweep execution cannot be reclaimed, failed, or cancelled'
            USING ERRCODE = '55000';
    END IF;
    -- ── The no-send proof ──────────────────────────────────────────────
    --
    -- expired_unsent is the only terminal a committed execution may reach, and
    -- it exists for exactly one reason: on a protocol whose signed bytes carry
    -- an expiration, the passing of that expiration without inclusion is a
    -- DEFINITIVE proof that those bytes can never be included. EVM has no such
    -- field -- a signed EVM transaction is valid forever -- so an EVM leg must
    -- never reach here, and the nonce test below is what stops it. Removing
    -- that test would let an EVM leg release its fee hold and re-plan while the
    -- original signed transaction is still minable, which is a double spend.
    IF NEW.status = 'expired_unsent' AND OLD.status <> 'expired_unsent' THEN
        -- ORDER BY generation DESC LIMIT 1, not an unordered read.
        --
        -- uq_evm_sweep_nonce_allocations_execution_generation permits ONE
        -- allocation per generation, so a leg that was reclaimed carries more
        -- than one. Without an ordering this proof would test the nonce-is-NULL
        -- and intent-exists facts against whichever row the scan happened to
        -- return -- possibly a terminalised earlier allocation -- while the live
        -- one told a different story. assert_evm_sweep_broadcast_state_consistency
        -- already orders its equivalent lookup; this did not.
        SELECT allocation.nonce, intent.id, intent.tx_hash
          INTO allocated_nonce, expired_intent_id, expired_intent_hash
          FROM public.evm_sweep_nonce_allocations AS allocation
          LEFT JOIN public.evm_sweep_signed_transaction_intents AS intent
            ON intent.evm_sweep_nonce_allocation_id = allocation.id
         WHERE allocation.evm_sweep_leg_execution_id = OLD.id
         ORDER BY allocation.generation DESC
         LIMIT 1;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'an EVM sweep execution with no allocation cannot expire unsent'
                USING ERRCODE = '23514';
        END IF;
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'a nonce-bearing sweep execution has no expiration and cannot expire unsent'
                USING ERRCODE = '55000';
        END IF;
        IF expired_intent_id IS NULL THEN
            RAISE EXCEPTION 'an unsigned sweep execution cannot expire unsent'
                USING ERRCODE = '23514';
        END IF;
        -- ── The second no-send proof: rejected before send (version 28) ──
        --
        -- A broadcast attempt durably rejected BEFORE its send is this
        -- system's own record that the bytes never left the process
        -- (`rejected`, network_send_attempted false). Every attempt of the
        -- intent must say so: one ambiguous or accepted attempt means the
        -- bytes may be on the wire, and only an expiration can answer that.
        -- This proof is family-neutral and available at once; the expiration
        -- proof below is only needed when the bytes may have been sent.
        SELECT EXISTS (
                   SELECT 1
                     FROM public.evm_sweep_broadcast_attempts AS attempt
                    WHERE attempt.signed_transaction_intent_id = expired_intent_id
               ) AND NOT EXISTS (
                   SELECT 1
                     FROM public.evm_sweep_broadcast_attempts AS attempt
                    WHERE attempt.signed_transaction_intent_id = expired_intent_id
                      AND NOT (
                          attempt.status = 'rejected' AND
                          (attempt.safe_context->>'network_send_attempted') = 'false'
                      )
               )
          INTO rejected_before_send;
        IF NOT rejected_before_send THEN
            -- ── The expiration proofs, one per family (version 30) ──────
            --
            -- Each family's signed bytes carry their own horizon, and each
            -- sidecar holds it. Tron: the expiration inside the bytes, against
            -- the chain's clock (version 43). XRPL: LastLedgerSequence, compared with the ledger the
            -- scanner has committed (next_position is the first ledger not
            -- yet scanned, so every ledger below it is in chain_transactions).
            -- Solana: lastValidBlockHeight, a BLOCK HEIGHT, compared with the
            -- height of the newest canonical block the scanner committed,
            -- which the Solana source records in the block's metadata; slots
            -- skip and heights do not, so a checkpoint position cannot stand
            -- in for it. An intent with no sidecar at all has no proof.
            SELECT sidecar.expiration
              INTO intent_expiration
              FROM public.tron_sweep_transaction_intents AS sidecar
             WHERE sidecar.signed_transaction_intent_id = expired_intent_id;
            IF FOUND THEN
                IF NOT public.tron_sweep_expiration_has_passed(expired_intent_id) THEN
                    RAISE EXCEPTION 'a sweep intent whose expiration the scanner has not passed cannot be terminalized unsent'
                        USING ERRCODE = '55000';
                END IF;
            ELSE
                SELECT sidecar.last_ledger_sequence
                  INTO xrpl_last_ledger
                  FROM public.xrpl_sweep_transaction_intents AS sidecar
                 WHERE sidecar.signed_transaction_intent_id = expired_intent_id;
                IF FOUND THEN
                    IF NOT EXISTS (
                        SELECT 1
                          FROM public.chain_sync_checkpoints AS checkpoint
                         WHERE checkpoint.blockchain_id = OLD.blockchain_id
                           AND checkpoint.stream = 'live:xrpl:canonical:v1'
                           AND checkpoint.next_position > xrpl_last_ledger
                    ) THEN
                        RAISE EXCEPTION 'a sweep intent whose last ledger the scanner has not passed cannot be terminalized unsent'
                            USING ERRCODE = '55000';
                    END IF;
                ELSE
                    SELECT sidecar.last_valid_block_height
                      INTO solana_horizon
                      FROM public.solana_sweep_transaction_intents AS sidecar
                     WHERE sidecar.signed_transaction_intent_id = expired_intent_id;
                    IF NOT FOUND THEN
                        RAISE EXCEPTION 'expiring a sweep intent unsent requires its protocol expiration record'
                            USING ERRCODE = '23503';
                    END IF;
                    SELECT (block.metadata->>'block_height')::bigint
                      INTO observed_height
                      FROM public.chain_blocks AS block
                     WHERE block.blockchain_id = OLD.blockchain_id
                       AND block.status = 'canonical'
                       AND (block.metadata->>'block_height') IS NOT NULL
                     ORDER BY block.position DESC
                     LIMIT 1;
                    IF observed_height IS NULL OR observed_height <= solana_horizon THEN
                        RAISE EXCEPTION 'a sweep intent whose blockhash horizon the scanner has not passed cannot be terminalized unsent'
                            USING ERRCODE = '55000';
                    END IF;
                END IF;
            END IF;
        END IF;
        -- A started attempt is a send this transaction does not own the
        -- outcome of. Terminalizing under it would race the worker that is
        -- still inside its RPC call.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = expired_intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'a sweep intent with a started broadcast attempt cannot expire unsent'
                USING ERRCODE = '40001';
        END IF;
        -- And the chain must not already hold it. Expiration proves it cannot
        -- be included FROM NOW ON; it says nothing about a block that already
        -- included it before the deadline.
        IF EXISTS (
            SELECT 1
              FROM public.chain_transactions AS chain_transaction
             WHERE chain_transaction.blockchain_id = OLD.blockchain_id
               AND chain_transaction.tx_hash = expired_intent_hash
               AND chain_transaction.state <> 'reverted'
        ) THEN
            RAISE EXCEPTION 'a sweep intent already on the chain cannot expire unsent'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND
         NEW.status IN ('signing','failed','cancelled')) OR
        (OLD.status = 'signing' AND
         NEW.status IN (
             'broadcast','reconciliation_required','failed',
             'operator_attention','cancelled','expired_unsent'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN (
             'settled','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN ('broadcast','operator_attention','expired_unsent')) OR
        (OLD.status = 'settled' AND NEW.status = 'reorg_pending') OR
        (OLD.status = 'reorg_pending' AND
         NEW.status IN ('settled','operator_attention'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep leg execution status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF OLD.status = 'signing' THEN
            IF NEW.lease_owner IS NOT DISTINCT FROM OLD.lease_owner AND
               NEW.lease_acquired_at IS NOT DISTINCT FROM OLD.lease_acquired_at AND
               NEW.lease_fencing_token = OLD.lease_fencing_token AND
               NEW.attempt_count = OLD.attempt_count AND
               NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
               OLD.lease_expires_at > clock_timestamp() AND
               NEW.lease_expires_at >= OLD.lease_expires_at AND
               NEW.lease_expires_at > clock_timestamp() THEN
                NULL; -- A live owner may only extend, never shorten, its lease.
            ELSIF NOT has_nonce_allocation AND NOT has_signed_intent AND
                  OLD.lease_expires_at <= clock_timestamp() AND
                  NEW.lease_fencing_token = OLD.lease_fencing_token + 1 AND
                  NEW.attempt_count = OLD.attempt_count + 1 AND
                  NEW.lease_acquired_at >= OLD.lease_expires_at AND
                  NEW.lease_expires_at > NEW.lease_acquired_at AND
                  NEW.last_attempt_at IS NOT DISTINCT FROM NEW.lease_acquired_at AND
                  NEW.updated_at >= NEW.lease_acquired_at THEN
                NULL; -- An expired, evidence-free preparation may be reclaimed.
            ELSE
                RAISE EXCEPTION 'invalid EVM sweep signing lease renewal or reclaim'
                    USING ERRCODE = '40001';
            END IF;
        ELSIF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
              NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
              NEW.lease_expires_at IS DISTINCT FROM OLD.lease_expires_at OR
              NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
              NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
              NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep execution ownership can change only through a fenced claim'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'queued' AND NEW.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.lease_acquired_at IS NULL OR
           NEW.lease_expires_at <= NEW.lease_acquired_at OR
           NEW.last_attempt_at IS DISTINCT FROM NEW.lease_acquired_at OR
           NEW.updated_at < NEW.lease_acquired_at THEN
            RAISE EXCEPTION 'EVM sweep preparation claim requires exact next fence and attempt'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep signing completion cannot rewrite its claim fence'
                USING ERRCODE = '40001';
        END IF;
        IF NEW.status IN ('failed','cancelled') AND has_nonce_allocation THEN
            RAISE EXCEPTION 'nonce-bearing EVM sweep execution cannot be failed or cancelled'
                USING ERRCODE = '55000';
        END IF;
    ELSIF NEW.lease_fencing_token <> OLD.lease_fencing_token OR
          NEW.attempt_count <> OLD.attempt_count OR
          NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
        RAISE EXCEPTION 'EVM sweep lifecycle transition cannot rewrite its claim fence'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$function$;

DROP FUNCTION public.tron_chain_time_has_passed(checked_blockchain_id uuid, checked_instant timestamp with time zone);

COMMIT;
