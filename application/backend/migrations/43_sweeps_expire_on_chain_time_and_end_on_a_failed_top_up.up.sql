BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 43 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 43 -- two sweep exits.
--   * Tron's expiry proof reads the chain's clock: the newest canonical block the live checkpoint
--     covers must be stamped past the expiration, as tron_signed_send_is_provably_absent does for
--     withdrawals. On the wall clock a scanner behind the chain released a hold for bytes that
--     could still land.
--   * A two-leg plan whose gas top-up executed and failed on chain ends. Its token leg can never be
--     created and the fee the top-up paid is already its own evm_sweep_fee_settlements row, so the
--     item is skipped and the hold released as gas_top_up_failed, which frees both address lanes.
--     The top-up's nonce was spent by the failed transaction, so no signed bytes remain to land.

-- One proof for the trigger and the lane's selector, so the two cannot disagree.
CREATE FUNCTION public.tron_sweep_expiration_has_passed(checked_intent_id uuid) RETURNS boolean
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

ALTER FUNCTION public.tron_sweep_expiration_has_passed(checked_intent_id uuid) OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.tron_sweep_expiration_has_passed(checked_intent_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.tron_sweep_expiration_has_passed(checked_intent_id uuid) TO fiatless_runtime;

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

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_fee_reservation()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    locked_account UUID;
    settled_total NUMERIC;
    settled_count INTEGER;
    completing_count INTEGER;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep fee reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.native_chain_asset_id IS DISTINCT FROM OLD.native_chain_asset_id OR
       NEW.project_asset_account_id IS DISTINCT FROM OLD.project_asset_account_id OR
       NEW.native_plan_id IS DISTINCT FROM OLD.native_plan_id OR
       NEW.erc20_plan_id IS DISTINCT FROM OLD.erc20_plan_id OR
       NEW.plan_generation IS DISTINCT FROM OLD.plan_generation OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.reservation_token IS DISTINCT FROM OLD.reservation_token OR
       NEW.reserved_by IS DISTINCT FROM OLD.reserved_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep fee reservation identity and amount are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('released','consumed') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep fee reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'active EVM sweep fee reservations change only by release or settlement'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (
            OLD.status = 'active' AND NEW.status = 'released' AND
            NEW.release_reason_code IN (
                'session_cancelled','expired_without_inclusion',
                'preparation_attempts_exhausted','rejected_before_send',
                'gas_top_up_failed'
            ) AND
            NEW.released_by IS NOT NULL AND btrim(NEW.released_by) <> '' AND
            NEW.terminal_at IS NOT NULL
        ) OR (
            OLD.status = 'active' AND NEW.status = 'consumed' AND
            NEW.terminal_at IS NOT NULL
        )
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep fee reservation transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status = 'consumed' THEN
        SELECT COALESCE(sum(settlement.amount), 0), count(*)
          INTO settled_total, settled_count
          FROM public.evm_sweep_fee_settlements AS settlement
         WHERE settlement.fee_reservation_id = NEW.id;
        -- The completing posting must be one of this hold's own fee
        -- settlements, so a hold can never be closed against a stranger.
        SELECT count(*) INTO completing_count
          FROM public.evm_sweep_fee_settlements AS settlement
         WHERE settlement.fee_reservation_id = NEW.id
           AND settlement.project_asset_posting_id = NEW.settlement_posting_id;
        -- A hold closed without a posting was charged nothing: every leg on
        -- it settled at zero (migration 27). Otherwise the completing posting
        -- must be one of its own settlements, as before.
        IF settled_count = 0 OR settled_total > NEW.amount OR (
               CASE WHEN NEW.settlement_posting_id IS NULL
                    THEN settled_total <> 0
                    ELSE completing_count <> 1
               END
           ) THEN
            RAISE EXCEPTION 'consumed EVM sweep fee reservation requires its own fee settlements within the reserved maximum'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT account.id
      INTO locked_account
      FROM public.project_asset_accounts AS account
     WHERE account.id = OLD.project_asset_account_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep fee reservation account disappeared'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
DECLARE
    has_expired_unsent_execution BOOLEAN;
    has_exhausted_preparation BOOLEAN;
    has_failed_top_up BOOLEAN;
    has_consumed_fee_hold BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep items cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.deposit_wallet_id IS DISTINCT FROM OLD.deposit_wallet_id OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.derivation_path IS DISTINCT FROM OLD.derivation_path OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep item identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    -- 'settled' joins the terminal set. A finished sweep is spent evidence: a
    -- later session may already have enrolled this address for this asset, so
    -- reopening the row would put two live items on one lane behind the back of
    -- uq_evm_sweep_items_active_lane.
    IF OLD.status IN ('settled','skipped','cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep items are immutable'
            USING ERRCODE = '55000';
    END IF;

    -- The proofs for the skip arms, read once and only when needed.
    has_expired_unsent_execution := FALSE;
    has_exhausted_preparation := FALSE;
    has_failed_top_up := FALSE;
    IF OLD.status = 'reserved' AND NEW.status = 'skipped' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'expired_unsent'
        ) INTO has_expired_unsent_execution;
        -- The second admitted proof, added by migration 112. An EVM execution can
        -- never expire unsent, because an EVM transaction carries no expiration to
        -- prove non-inclusion from, so before this arm existed a two-leg sweep
        -- whose token leg could never be prepared had NO exit at all: its hold
        -- stayed 'active' forever, and an active hold also keeps the address in
        -- active_evm_address_lanes, so the address became unsweepable for every
        -- asset.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'preparation_attempts_exhausted'
        ) INTO has_exhausted_preparation;
        -- Version 43: its gas top-up executed and failed on chain, so the token leg can never run.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.kind = 'gas_top_up'
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'protocol_execution_failed'
        ) INTO has_failed_top_up;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation AND
           NOT has_failed_top_up THEN
            RAISE EXCEPTION
                'a reserved EVM sweep item may only be skipped once its execution expired unsent, exhausted its preparation attempts, or its gas top-up failed'
                USING ERRCODE = '55000';
        END IF;
        -- ck_evm_sweep_items_skip already demands a non-blank reason. Pinning the
        -- exact value is what stops this arm being reused for an unrelated skip:
        -- a released hold must always be traceable to the proof that justified it.
        IF has_expired_unsent_execution AND
           NEW.skip_reason_code IS DISTINCT FROM 'expired_unsent' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item requires the expired_unsent reason code'
                USING ERRCODE = '23514';
        END IF;
        -- The second arm pins its own code for the same reason. Accepting either
        -- code against either proof would let one arm launder the other's
        -- evidence, and the release_reason_code on the hold is chosen to match.
        IF NOT has_expired_unsent_execution AND has_exhausted_preparation AND
           NEW.skip_reason_code IS DISTINCT FROM 'preparation_attempts_exhausted' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on an exhausted preparation requires the preparation_attempts_exhausted reason code'
                USING ERRCODE = '23514';
        END IF;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation AND
           NEW.skip_reason_code IS DISTINCT FROM 'gas_top_up_failed' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on a failed gas top-up requires the gas_top_up_failed reason code'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    -- The proof for the settled arm. A consumed hold is the database's own
    -- statement that every leg this item's plan called for has charged its fee,
    -- so it is exactly the evidence "the sweep finished" needs. Anything weaker
    -- would let a writer free the address lane while a second leg is still in
    -- flight, and the next session would plan the same address twice.
    has_consumed_fee_hold := FALSE;
    IF OLD.status = 'reserved' AND NEW.status = 'settled' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
             WHERE reservation.evm_sweep_item_id = NEW.id
               AND reservation.blockchain_id = NEW.blockchain_id
               AND reservation.status = 'consumed'
        ) INTO has_consumed_fee_hold;
        IF NOT has_consumed_fee_hold THEN
            RAISE EXCEPTION
                'a reserved EVM sweep item may only settle once its fee hold is consumed'
                USING ERRCODE = '55000';
        END IF;
        IF NEW.skip_reason_code IS NOT NULL THEN
            RAISE EXCEPTION 'a settled EVM sweep item carries no skip reason'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('reserved','skipped','cancelled')) OR
        (OLD.status = 'reserved' AND NEW.status = 'cancelled') OR
        (OLD.status = 'reserved' AND NEW.status = 'skipped' AND
         (has_expired_unsent_execution OR has_exhausted_preparation OR
          has_failed_top_up)) OR
        (OLD.status = 'reserved' AND NEW.status = 'settled' AND
         has_consumed_fee_hold)
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep item status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.assert_evm_sweep_execution_parent_consistency(checked_session_id uuid)
 RETURNS void
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    IF checked_session_id IS NULL THEN
        RAISE EXCEPTION 'EVM sweep execution consistency requires a session'
            USING ERRCODE = '23503';
    END IF;
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_leg_executions AS execution
          JOIN public.evm_sweep_items AS item
            ON item.id = execution.evm_sweep_item_id
           AND item.session_id = execution.session_id
          JOIN public.evm_sweep_sessions AS session
            ON session.id = execution.session_id
          JOIN public.evm_sweep_fee_reservations AS reservation
            ON reservation.id = execution.fee_reservation_id
           AND reservation.evm_sweep_item_id = execution.evm_sweep_item_id
         WHERE execution.session_id = checked_session_id
           AND (
               (
                   execution.status = 'cancelled' AND NOT (
                       session.status = 'cancelled' AND
                       item.status = 'cancelled' AND
                       reservation.status = 'released'
                   )
               ) OR (
                   -- Two legs share one hold, so the first to settle leaves it
                   -- active: it is still paying for the second. Which of the
                   -- two states is correct is decided below, by counting the
                   -- fees actually charged against it — and the item follows
                   -- the hold, reserved while it is active and settled once it
                   -- is consumed.
                   execution.status IN ('settled','reorg_pending') AND NOT (
                       session.status = 'planned' AND (
                           (
                               item.status IN ('reserved','settled') AND
                               reservation.status IN ('active','consumed')
                           ) OR (
                               -- MIGRATION 81. A SIBLING leg on this hold
                               -- expired unsent, which ends the plan: the item
                               -- leaves the lane skipped and the hold goes back
                               -- to the project. This leg is not being rewritten
                               -- and its spend is not being forgotten -- the fee
                               -- it charged is an immutable
                               -- evm_sweep_fee_settlements row, and the money
                               -- itself is a network_fee posting canonical
                               -- ingestion wrote against the same transaction.
                               -- The reservation released around them is a
                               -- MAXIMUM that was never reached, not the fee.
                               --
                               -- Without this arm the two-leg TRC-20 flow had no
                               -- ending at all: a settled gas top-up whose token
                               -- leg expired unsent could not have its hold
                               -- released, so migration 61 refused to complete
                               -- the session, so no second session could open
                               -- for that asset, so the asset stopped being
                               -- swept -- for every other wallet too, on one
                               -- wedged item.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code IN
                                   ('expired_without_inclusion','rejected_before_send') AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'expired_unsent'
                               )
                           ) OR (
                               -- MIGRATION 112. The same ending as migration 81's
                               -- arm above, reached the only way EVM can reach it:
                               -- a SIBLING leg on this hold exhausted its
                               -- preparation attempts and was escalated. EVM
                               -- cannot use the expired_unsent arm at all, because
                               -- an EVM transaction has no expiration to prove
                               -- non-inclusion from.
                               --
                               -- This settled leg is not rewritten and its spend is
                               -- not forgotten: its fee is an immutable
                               -- evm_sweep_fee_settlements row and the money is a
                               -- network_fee posting. The reservation released
                               -- around them is a MAXIMUM never reached.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'preparation_attempts_exhausted' AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'operator_attention'
                                      AND sibling.attention_reason_code = 'preparation_attempts_exhausted'
                               )
                           )
                       )
                   )
               ) OR (
                   -- A parked execution keeps whichever hold state it held when
                   -- it parked: consumed if it had already settled, active if it
                   -- never got that far. Which one is not the schema's business
                   -- once a human owns the row, but it must still be one of them.
                   execution.status = 'operator_attention' AND NOT (
                       session.status = 'planned' AND (
                           (
                               item.status IN ('reserved','settled') AND
                               reservation.status IN ('active','consumed')
                           ) OR (
                               -- MIGRATION 112's exit. An execution escalated
                               -- because its preparation attempts ran out has given
                               -- its hold back and skipped its item, the same shape
                               -- the expired_unsent arm takes. Narrowed to that
                               -- exact attention code, and all three codes must
                               -- agree, so no other operator_attention case is
                               -- relaxed by this.
                               execution.attention_reason_code = 'preparation_attempts_exhausted' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'preparation_attempts_exhausted' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'preparation_attempts_exhausted'
                           ) OR (
                               -- Version 43: a gas top-up that executed and failed on chain ends its
                               -- plan the same way; the fee it paid is its own settlement row.
                               execution.kind = 'gas_top_up' AND
                               execution.attention_reason_code = 'protocol_execution_failed' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'gas_top_up_failed' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'gas_top_up_failed'
                           )
                       )
                   )
               ) OR (
                   -- An expiration that passed with the bytes off-chain
                   -- means the fee was never spent, so the hold must go
                   -- back to the project. The item leaves the active lane
                   -- as skipped: a later session re-observes the balance
                   -- and plans afresh, which is why this is not a retry of
                   -- the same plan at a second signing generation.
                   execution.status = 'expired_unsent' AND NOT (
                       session.status = 'planned' AND
                       item.status = 'skipped' AND
                       reservation.status = 'released' AND
                       reservation.release_reason_code IN ('expired_without_inclusion','rejected_before_send')
                   )
               ) OR (
                   execution.status NOT IN (
                       'cancelled','settled','reorg_pending','operator_attention',
                       'expired_unsent'
                   ) AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'active'
                   )
               ) OR (
                   -- `nonce IS NOT NULL` rather than mere existence: a
                   -- Tron allocation exists to hold the address lane and
                   -- burns no replay slot, so a leg that failed before it
                   -- ever signed is not evidence of a spendable nonce.
                   execution.status = 'failed' AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                          AND allocation.nonce IS NOT NULL
                   )
               ) OR (
                   -- A nonce-bearing execution must never lose its hold. The
                   -- accepted set is active-or-consumed rather than active alone
                   -- so a settled leg that later parked still satisfies it; the
                   -- arms above already pin the exact hold for every status that
                   -- is not parked.
                   execution.status NOT IN (
                       'settled','reorg_pending','expired_unsent'
                   ) AND
                   (session.status <> 'planned' OR
                    item.status NOT IN ('reserved','settled') OR
                    reservation.status NOT IN ('active','consumed')) AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                          AND allocation.nonce IS NOT NULL
                          -- Version 43: except the nonce a failed top-up's own transaction spent.
                          AND NOT (
                              allocation.status = 'confirmed' AND
                              execution.status = 'operator_attention' AND
                              execution.kind = 'gas_top_up' AND
                              execution.attention_reason_code = 'protocol_execution_failed'
                          )
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep execution, parent, and fee-hold lifecycle must change atomically before signing'
            USING ERRCODE = '23514';
    END IF;

    -- A hold is consumed exactly when every leg its plan called for has charged
    -- its fee. Both directions matter: consuming early would release money the
    -- remaining leg still has to spend, and leaving it active once every leg
    -- has paid would hold the project's balance down forever.
    --
    -- The count is over fee settlements, not over legs currently in 'settled'.
    -- A settlement record is immutable evidence that money actually left; a
    -- leg's status is not, because a reorg moves a settled leg back out. Keying
    -- on the mutable one would demand that a consumed hold un-consume itself,
    -- which terminal-immutability forbids and which would be wrong anyway —
    -- the fee was really paid.
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.session_id = checked_session_id
           AND reservation.status IN ('active','consumed')
           AND (
               reservation.status = 'consumed'
           ) IS DISTINCT FROM (
               (
                   SELECT count(*)
                     FROM public.evm_sweep_fee_settlements AS settlement
                    WHERE settlement.fee_reservation_id = reservation.id
               ) = (
                   CASE
                       WHEN reservation.native_plan_id IS NOT NULL THEN 1
                       ELSE (
                           SELECT count(*)
                             FROM public.evm_sweep_erc20_plan_legs AS leg
                            WHERE leg.erc20_plan_id = reservation.erc20_plan_id
                              AND leg.blockchain_id = reservation.blockchain_id
                       )
                   END
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee hold is consumed exactly when every planned leg has charged its fee'
            USING ERRCODE = '23514';
    END IF;
END;
$function$;

ALTER TABLE evm_sweep_fee_reservations
    DROP CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle;
ALTER TABLE evm_sweep_fee_reservations
    ADD CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle
    CHECK (((((status)::text = 'active'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NULL) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'released'::text) AND (release_reason_code IS NOT NULL) AND ((release_reason_code)::text = ANY (ARRAY[('session_cancelled'::character varying)::text, ('expired_without_inclusion'::character varying)::text, ('preparation_attempts_exhausted'::character varying)::text, ('rejected_before_send'::character varying)::text, ('gas_top_up_failed'::character varying)::text])) AND (released_by IS NOT NULL) AND (btrim((released_by)::text) <> ''::text) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'consumed'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at))));

COMMIT;
