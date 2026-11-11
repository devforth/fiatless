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

-- A sweep session holds every wallet that asked for the asset, and every write to one of its items, holds, plans or
-- legs re-read the whole session at commit: a session of N items cost O(N^2). The checks below are the two session
-- checks verbatim with the session's items narrowed to the written one (TestTheItemChecksAreTheSessionChecksForOneItem
-- compares them). A session's own row is still checked whole, when a column those checks read changes.
--
-- The reserve window walks a network's queued items in id order and stops at its window.
CREATE INDEX idx_evm_sweep_items_queued ON public.evm_sweep_items (blockchain_id, id) WHERE status = 'queued';

-- A key check into (id, blockchain_id) was planned through the network's index with id a filter once statistics
-- taken over a few wallets called the network column unique: each check then read the network's every wallet. A
-- network is never that selective, so no sample may say otherwise (TestAWriteToOneSweepItemReadsThatItemOnly).
ALTER TABLE public.deposit_wallets ALTER COLUMN blockchain_id SET (n_distinct = 1);
ANALYZE public.deposit_wallets;


CREATE OR REPLACE FUNCTION public.assert_evm_sweep_item_reservation_consistency(checked_session_id uuid, checked_item_id uuid)
 RETURNS void
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
DECLARE
    session_status TEXT;
    session_cancelled_by TEXT;
    session_cancelled_at TIMESTAMPTZ;
BEGIN
    SELECT session.status, session.cancelled_by, session.cancelled_at
      INTO session_status, session_cancelled_by, session_cancelled_at
      FROM public.evm_sweep_sessions AS session
     WHERE session.id = checked_session_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep reservation session is missing'
            USING ERRCODE = '23503';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_items AS item
         WHERE item.id = checked_item_id
           AND (item.status IN ('reserved','settled')) IS DISTINCT FROM EXISTS (
               SELECT 1
                 FROM public.evm_sweep_fee_reservations AS reservation
                WHERE reservation.evm_sweep_item_id = item.id
                  AND reservation.status IN ('active','consumed')
           )
    ) THEN
        RAISE EXCEPTION 'reserved EVM sweep item and active fee hold must exist together'
            USING ERRCODE = '23514';
    END IF;

    IF session_status = 'cancelled' AND (
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_items AS item
             WHERE item.id = checked_item_id
               AND item.status NOT IN ('skipped','cancelled')
        ) OR EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
              JOIN public.evm_sweep_items AS item
                ON item.id = reservation.evm_sweep_item_id
             WHERE item.id = checked_item_id
               AND reservation.status = 'active'
        )
    ) THEN
        RAISE EXCEPTION 'cancelled EVM sweep session must release holds and terminalize items atomically'
            USING ERRCODE = '23514';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.id = checked_item_id
           AND (
               (reservation.status = 'active' AND (
                    item.status <> 'reserved' OR session_status <> 'planned'
               )) OR
               -- A consumed hold means every planned leg charged its fee, which
               -- is the end of this item's sweep. The session stays 'planned'
               -- forever (that is its planning OUTCOME, not a lifecycle stage —
               -- see migration 61), so only the item moves.
               (reservation.status = 'consumed' AND (
                    item.status <> 'settled' OR session_status <> 'planned'
               )) OR
               (reservation.status = 'released' AND
                reservation.release_reason_code = 'session_cancelled' AND (
                    item.status <> 'cancelled' OR session_status <> 'cancelled' OR
                    reservation.released_by IS DISTINCT FROM session_cancelled_by OR
                    reservation.terminal_at > session_cancelled_at
               )) OR
               -- A hold released because the signed bytes expired unsent
               -- belongs to a session that is still planned and to an item
               -- that left the lane. It has no cancellation to agree with,
               -- so it is checked against its own evidence instead.
               (reservation.status = 'released' AND
                reservation.release_reason_code IN ('expired_without_inclusion','rejected_before_send') AND (
                    item.status <> 'skipped' OR session_status <> 'planned' OR NOT EXISTS (
                        SELECT 1
                          FROM public.evm_sweep_leg_executions AS execution
                         WHERE execution.fee_reservation_id = reservation.id
                           AND execution.status = 'expired_unsent'
                    )
               ))
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee hold lifecycle conflicts with item/session evidence'
            USING ERRCODE = '23514';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.id = checked_item_id
           AND NOT (
               (
                   reservation.native_plan_id IS NOT NULL AND
                   reservation.erc20_plan_id IS NULL AND
                   EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_native_plans AS plan
                         JOIN public.chain_assets AS asset
                           ON asset.id = plan.chain_asset_id
                          AND asset.blockchain_id = plan.blockchain_id
                        WHERE plan.id = reservation.native_plan_id
                          AND plan.evm_sweep_item_id = reservation.evm_sweep_item_id
                          AND plan.blockchain_id = reservation.blockchain_id
                          AND plan.chain_asset_id = reservation.native_chain_asset_id
                          AND plan.plan_generation = reservation.plan_generation
                          AND plan.outcome = 'native_transfer'
                          AND asset.standard = 'native'
                          AND asset.amount_model = 'atomic_integer'
                          AND reservation.amount *
                              power(10::numeric, asset.decimals) =
                              plan.maximum_fee_atomic
                          AND NOT EXISTS (
                              SELECT 1
                                FROM public.evm_sweep_native_plans AS newer
                               WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                                 AND newer.plan_generation > plan.plan_generation
                          )
                   )
               ) OR (
                   reservation.native_plan_id IS NULL AND
                   reservation.erc20_plan_id IS NOT NULL AND
                   EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_erc20_plans AS plan
                         JOIN public.chain_assets AS asset
                           ON asset.id = plan.native_chain_asset_id
                          AND asset.blockchain_id = plan.blockchain_id
                        WHERE plan.id = reservation.erc20_plan_id
                          AND plan.evm_sweep_item_id = reservation.evm_sweep_item_id
                          AND plan.blockchain_id = reservation.blockchain_id
                          AND plan.native_chain_asset_id = reservation.native_chain_asset_id
                          AND plan.plan_generation = reservation.plan_generation
                          AND plan.outcome = 'token_transfer'
                          AND asset.standard = 'native'
                          AND asset.amount_model = 'atomic_integer'
                          AND reservation.amount *
                              power(10::numeric, asset.decimals) =
                              plan.aggregate_maximum_fee_atomic
                          AND NOT EXISTS (
                              SELECT 1
                                FROM public.evm_sweep_erc20_plans AS newer
                               WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                                 AND newer.plan_generation > plan.plan_generation
                          )
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee reservation provenance conflicts with its plan'
            USING ERRCODE = '23514';
    END IF;
END;
$function$;

CREATE OR REPLACE FUNCTION public.assert_evm_sweep_item_execution_parent_consistency(checked_session_id uuid, checked_item_id uuid)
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
         WHERE execution.evm_sweep_item_id = checked_item_id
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
         WHERE item.id = checked_item_id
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

-- Each connection plans these once and keeps the plan: one made while the tables were small read them whole as they grew.
ALTER FUNCTION public.assert_evm_sweep_item_reservation_consistency(checked_session_id uuid, checked_item_id uuid)
    SET enable_seqscan = off;
ALTER FUNCTION public.assert_evm_sweep_item_execution_parent_consistency(checked_session_id uuid, checked_item_id uuid)
    SET enable_seqscan = off;

REVOKE ALL ON FUNCTION public.assert_evm_sweep_item_reservation_consistency(checked_session_id uuid, checked_item_id uuid)
    FROM PUBLIC;
-- As version 24 granted the session check: the lane's trigger calls it with the lane's rights.
GRANT EXECUTE ON FUNCTION
    public.assert_evm_sweep_item_reservation_consistency(checked_session_id uuid, checked_item_id uuid)
    TO fiatless_runtime;
REVOKE ALL ON FUNCTION
    public.assert_evm_sweep_item_execution_parent_consistency(checked_session_id uuid, checked_item_id uuid)
    FROM PUBLIC;

CREATE OR REPLACE FUNCTION public.check_evm_sweep_reservation_consistency() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    checked_session_id UUID;
    checked_item_id UUID;
BEGIN
    IF TG_TABLE_NAME = 'evm_sweep_sessions' THEN
        -- The only session columns the checks read.
        IF TG_OP = 'UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status AND
           NEW.cancelled_by IS NOT DISTINCT FROM OLD.cancelled_by AND
           NEW.cancelled_at IS NOT DISTINCT FROM OLD.cancelled_at THEN
            RETURN NULL;
        END IF;
        PERFORM public.assert_evm_sweep_reservation_consistency(NEW.id);
        RETURN NULL;
    ELSIF TG_TABLE_NAME = 'evm_sweep_items' THEN
        checked_session_id := NEW.session_id;
        checked_item_id := NEW.id;
    ELSIF TG_TABLE_NAME = 'evm_sweep_fee_reservations' THEN
        SELECT item.session_id, item.id
          INTO checked_session_id, checked_item_id
          FROM public.evm_sweep_items AS item
         WHERE item.id = NEW.evm_sweep_item_id;
    ELSIF TG_TABLE_NAME = 'evm_sweep_erc20_plan_legs' THEN
        SELECT item.session_id, item.id
          INTO checked_session_id, checked_item_id
          FROM public.evm_sweep_erc20_plans AS plan
          JOIN public.evm_sweep_items AS item
            ON item.id = plan.evm_sweep_item_id
         WHERE plan.id = NEW.erc20_plan_id;
    ELSE
        SELECT item.session_id, item.id
          INTO checked_session_id, checked_item_id
          FROM public.evm_sweep_items AS item
         WHERE item.id = NEW.evm_sweep_item_id;
    END IF;
    PERFORM public.assert_evm_sweep_item_reservation_consistency(checked_session_id, checked_item_id);
    IF TG_TABLE_NAME = 'evm_sweep_erc20_plan_legs' THEN
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
             WHERE reservation.erc20_plan_id = NEW.erc20_plan_id
        ) THEN
            RAISE EXCEPTION 'EVM sweep ERC-20 plan legs are frozen once fee reservation evidence exists'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION public.check_evm_sweep_execution_parent_consistency() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    checked_session_id UUID;
    checked_item_id UUID;
BEGIN
    IF TG_TABLE_NAME = 'evm_sweep_sessions' THEN
        -- The only session column the checks read.
        IF TG_OP = 'UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status THEN
            RETURN NULL;
        END IF;
        PERFORM public.assert_evm_sweep_execution_parent_consistency(NEW.id);
        RETURN NULL;
    ELSIF TG_TABLE_NAME = 'evm_sweep_items' THEN
        checked_session_id := NEW.session_id;
        checked_item_id := NEW.id;
    ELSIF TG_TABLE_NAME = 'evm_sweep_fee_reservations' THEN
        SELECT item.session_id, item.id
          INTO checked_session_id, checked_item_id
          FROM public.evm_sweep_items AS item
         WHERE item.id = NEW.evm_sweep_item_id;
    ELSIF TG_TABLE_NAME = 'evm_sweep_leg_executions' THEN
        checked_session_id := NEW.session_id;
        checked_item_id := NEW.evm_sweep_item_id;
    ELSE
        RAISE EXCEPTION 'unsupported EVM sweep execution consistency relation'
            USING ERRCODE = '55000';
    END IF;
    PERFORM public.assert_evm_sweep_item_execution_parent_consistency(
        checked_session_id, checked_item_id
    );
    RETURN NULL;
END;
$$;

-- A payout claim that signed nothing goes back refunded on two more no-send codes: its cycle was cut (its deadline or
-- a stop) before signing finished, or the XRPL node's validated ledger had not moved, so signing again gave the bytes
-- the payout already holds.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_lease_fence() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.lease_fencing_token < OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'withdrawal lease fencing token cannot decrease'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status = 'queued' AND NEW.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.last_attempt_at IS NULL THEN
            RAISE EXCEPTION 'a withdrawal signing claim must increment its fence/attempt and record attempt time exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'withdrawal lease fencing token may change only when queued work is claimed for signing'
            USING ERRCODE = '23514';
    END IF;
    -- NULL, as a missing last_error makes it, is no proof of a refund.
    IF NOT (OLD.status = 'queued' AND NEW.status = 'signing') AND
       NEW.attempt_count IS DISTINCT FROM OLD.attempt_count AND NOT COALESCE((
           OLD.status = 'signing' AND NEW.status = 'queued' AND
           NEW.attempt_count = OLD.attempt_count - 1 AND ((
               (NEW.last_error IN ('rpc_estimate_failed', 'reference_block_unavailable', 'blockhash_unavailable',
                                   'destination_token_account_unknown', 'trust_line_unavailable',
                                   'canonical_checkpoint_unavailable', 'project_account_frozen',
                                   'treasury_funds_insufficient', 'signing_interrupted',
                                   'validated_ledger_unchanged') OR
                -- This claim's own attempt re-sent an earlier claim's bytes and the node did not answer.
                (NEW.last_error = 'send_outcome_unknown' AND EXISTS (
                     SELECT 1
                       FROM public.outbound_broadcast_attempts AS resent
                      WHERE resent.withdrawal_id = OLD.id
                        AND resent.withdrawal_fencing_token = OLD.lease_fencing_token
                        AND resent.safe_error_code = NEW.last_error))) AND
               NOT EXISTS (
                   SELECT 1
                     FROM public.signed_transaction_intents AS intent
                    WHERE intent.withdrawal_id = OLD.id
                      AND intent.withdrawal_fencing_token = OLD.lease_fencing_token)) OR
               -- This claim's own send of a Bitcoin version, whichever claim signed it, recorded this refusal.
               (NEW.last_error IN ('node_not_ready', 'fee_below_node_floor') AND EXISTS (
                    SELECT 1
                      FROM public.outbound_broadcast_attempts AS sent
                      JOIN public.signed_transaction_intents AS intent
                        ON intent.id = sent.signed_transaction_intent_id
                     WHERE sent.withdrawal_id = OLD.id
                       AND sent.withdrawal_fencing_token = OLD.lease_fencing_token
                       AND sent.safe_error_code = NEW.last_error
                       AND intent.protocol = 'bitcoin')))), FALSE) THEN
        RAISE EXCEPTION 'withdrawal attempt count may change only on a fenced signing claim or a no-send refund'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'signing' AND NEW.status = 'signing' AND (
       NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
       NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
       NEW.lease_expires_at < OLD.lease_expires_at) THEN
        RAISE EXCEPTION 'running withdrawal lease ownership is fenced and expiry cannot decrease'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
