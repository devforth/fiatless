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

-- A first leg whose plan can no longer be signed on fresh evidence, or a gas top-up that missed twice, ends its plan
-- before any byte of it was signed: the leg parks as plan_expired_unsigned, its item skips for the next session to plan
-- again, and its fee hold goes back. The item trigger reads the proof that nothing was ever signed.

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
DECLARE
    has_expired_unsent_execution BOOLEAN;
    has_exhausted_preparation BOOLEAN;
    has_failed_top_up BOOLEAN;
    has_consumed_nonce BOOLEAN;
    has_consumed_fee_hold BOOLEAN;
    has_expired_plan BOOLEAN;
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
    has_consumed_nonce := FALSE;
    has_expired_plan := FALSE;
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
        -- Version 53: another transaction took its leg's nonce at a confirmed block, proven on the allocation.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
              JOIN public.evm_sweep_nonce_allocations AS allocation
                ON allocation.evm_sweep_leg_execution_id = execution.id
               AND allocation.blockchain_id = execution.blockchain_id
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'nonce_consumed_elsewhere'
               AND allocation.status = 'replaced'
        ) OR EXISTS (
            -- Version 93: or the nonce of a gas top-up a reorg sent back, its confirmed allocation proven taken now.
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
              JOIN public.evm_sweep_nonce_allocations AS allocation
                ON allocation.evm_sweep_leg_execution_id = execution.id
               AND allocation.blockchain_id = execution.blockchain_id
              JOIN public.evm_sweep_signed_transaction_intents AS intent
                ON intent.evm_sweep_nonce_allocation_id = allocation.id
               AND intent.evm_sweep_leg_execution_id = execution.id
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.kind = 'gas_top_up'
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code IN ('nonce_consumed_elsewhere', 'closed_by_operator')
               AND allocation.status = 'confirmed'
               AND public.evm_nonce_consumed_elsewhere(
                       allocation.blockchain_id, allocation.address, allocation.nonce, intent.tx_hash)
        ) INTO has_consumed_nonce;
        -- Version 96: a leg parked as its plan went stale, and no leg of the item ever allocated or signed.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'plan_expired_unsigned'
        ) AND NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
              JOIN public.evm_sweep_nonce_allocations AS allocation
                ON allocation.evm_sweep_leg_execution_id = execution.id
             WHERE execution.evm_sweep_item_id = NEW.id
        ) AND NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_signed_transaction_intents AS intent
             WHERE intent.evm_sweep_item_id = NEW.id
        ) INTO has_expired_plan;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation AND
           NOT has_failed_top_up AND NOT has_consumed_nonce AND NOT has_expired_plan THEN
            RAISE EXCEPTION
                'a reserved EVM sweep item may only be skipped once its execution expired unsent, exhausted its preparation attempts, or its gas top-up failed, or another transaction took its nonce, or its plan expired before any byte was signed'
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
           has_failed_top_up AND
           NEW.skip_reason_code IS DISTINCT FROM 'gas_top_up_failed' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on a failed gas top-up requires the gas_top_up_failed reason code'
                USING ERRCODE = '23514';
        END IF;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation AND
           NOT has_failed_top_up AND has_consumed_nonce AND
           NEW.skip_reason_code IS DISTINCT FROM 'nonce_consumed_elsewhere' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on a consumed nonce requires the nonce_consumed_elsewhere reason code'
                USING ERRCODE = '23514';
        END IF;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation AND
           NOT has_failed_top_up AND NOT has_consumed_nonce AND
           NEW.skip_reason_code IS DISTINCT FROM 'plan_expired_unsigned' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on an expired unsigned plan requires the plan_expired_unsigned reason code'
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
          has_failed_top_up OR has_consumed_nonce OR has_expired_plan)) OR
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
                           ) OR (
                               -- Version 53: a SIBLING leg's nonce was taken by another transaction.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'nonce_consumed_elsewhere' AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'operator_attention'
                                      AND sibling.attention_reason_code = 'nonce_consumed_elsewhere'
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
                           ) OR (
                               -- Version 53: its own nonce was taken by another transaction at a confirmed block.
                               execution.attention_reason_code = 'nonce_consumed_elsewhere' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'nonce_consumed_elsewhere' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'nonce_consumed_elsewhere'
                           ) OR (
                               -- Version 93: a reorged gas top-up the door closed; its item skipped on the proof.
                               execution.kind = 'gas_top_up' AND
                               execution.attention_reason_code = 'closed_by_operator' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'nonce_consumed_elsewhere' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'nonce_consumed_elsewhere'
                           ) OR (
                               -- Version 96: a leg parked before any byte was signed, its plan's evidence stale.
                               execution.attention_reason_code = 'plan_expired_unsigned' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'plan_expired_unsigned' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'plan_expired_unsigned'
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
                          -- Version 53: nor one another transaction took, proven on the allocation.
                          AND NOT (
                              allocation.status = 'replaced' AND
                              execution.status = 'operator_attention' AND
                              execution.attention_reason_code = 'nonce_consumed_elsewhere'
                          )
                          -- Version 93: nor a reorged gas top-up's confirmed one; its item skipped on the proof.
                          AND NOT (
                              allocation.status = 'confirmed' AND
                              execution.status = 'operator_attention' AND
                              execution.kind = 'gas_top_up' AND
                              execution.attention_reason_code IN ('nonce_consumed_elsewhere', 'closed_by_operator')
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
    overrun_total NUMERIC;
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
                'gas_top_up_failed','nonce_consumed_elsewhere',
                'plan_expired_unsigned'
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
        -- Every overrun its settlements admitted, as the negative sum of their incidents.
        SELECT COALESCE(sum(incident.amount), 0) INTO overrun_total
          FROM public.evm_sweep_fee_settlements AS settlement
          JOIN public.project_asset_postings AS posting ON posting.id = settlement.project_asset_posting_id
          JOIN public.chain_effects AS effect ON effect.id = posting.chain_effect_id
          JOIN public.chain_events AS event
            ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
          JOIN public.treasury_incidents AS incident
            ON incident.chain_transaction_id = event.chain_transaction_id
           AND incident.blockchain_id = event.blockchain_id
         WHERE settlement.fee_reservation_id = NEW.id
           AND incident.chain_asset_id = NEW.native_chain_asset_id
           AND incident.kind = 'fee_hold_overrun';
        IF settled_count = 0 OR settled_total > NEW.amount - overrun_total OR (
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

ALTER TABLE public.evm_sweep_fee_reservations
    DROP CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle;
ALTER TABLE public.evm_sweep_fee_reservations
    ADD CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle
    CHECK (((((status)::text = 'active'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NULL) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'released'::text) AND (release_reason_code IS NOT NULL) AND ((release_reason_code)::text = ANY (ARRAY[('session_cancelled'::character varying)::text, ('expired_without_inclusion'::character varying)::text, ('preparation_attempts_exhausted'::character varying)::text, ('rejected_before_send'::character varying)::text, ('gas_top_up_failed'::character varying)::text, ('nonce_consumed_elsewhere'::character varying)::text, ('plan_expired_unsigned'::character varying)::text])) AND (released_by IS NOT NULL) AND (btrim((released_by)::text) <> ''::text) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'consumed'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at))));

COMMIT;
