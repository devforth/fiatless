-- Migration 39: the TRC-20 leg pairing must mean what it says.
--
-- validate_new_evm_sweep_leg_execution is what binds a two-leg token sweep's
-- executions to their planned addresses: a token_transfer must run from the
-- planned source to the planned treasury, and a gas_top_up the other way. That
-- pairing is the only thing standing between a treasury key signing a token leg
-- and a deposit key signing a top-up.
--
-- Migration 33 wrote it with lower() on both sides. That is symmetric, so it
-- matched -- which is exactly why it survived review -- but it made the
-- comparison case-INSENSITIVE, and base58check addresses are case-SIGNIFICANT.
-- The check therefore asserted something weaker than it read as.
--
-- This restates the whole function, family-aware, matching what migration 37 did
-- for the address lane lock and what internal/evmsweep.ProtocolProfile carries
-- in Go. Nothing else in the body changes: CREATE OR REPLACE swaps the entire
-- definition, so every other guard is restated verbatim rather than assumed.
--
-- Behaviour on EVM is byte-for-byte identical: folds_case is TRUE there, so both
-- sides still go through lower().

CREATE OR REPLACE FUNCTION public.validate_new_evm_sweep_leg_execution()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    current_session_status TEXT;
    current_item_status TEXT;
    current_reservation_status TEXT;
    current_plan_generation BIGINT;
    current_native_plan_id UUID;
    current_erc20_plan_id UUID;
    plan_source_address TEXT;
    plan_treasury_address TEXT;
    plan_leg_count INTEGER;
    top_up_leg_id UUID;
    settled_top_up_count INTEGER;
    leg_namespace TEXT;
    folds_case BOOLEAN;
BEGIN
    IF NEW.status <> 'queued' OR NEW.max_attempts <> 20 OR
       NEW.lease_owner IS NOT NULL OR NEW.lease_acquired_at IS NOT NULL OR
       NEW.lease_expires_at IS NOT NULL OR NEW.lease_fencing_token <> 0 OR
       NEW.attempt_count <> 0 OR NEW.last_attempt_at IS NOT NULL OR
       NEW.failure_code IS NOT NULL OR NEW.attention_reason_code IS NOT NULL OR
       NEW.attention_requested_at IS NOT NULL OR NEW.cancelled_by IS NOT NULL OR
       NEW.cancel_reason_code IS NOT NULL OR NEW.cancelled_at IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep leg execution must start queued and unowned'
            USING ERRCODE = '23514';
    END IF;

    SELECT session.status, item.status, reservation.status,
           reservation.plan_generation,
           reservation.native_plan_id, reservation.erc20_plan_id
      INTO current_session_status, current_item_status,
           current_reservation_status, current_plan_generation,
           current_native_plan_id, current_erc20_plan_id
      FROM public.evm_sweep_sessions AS session
      JOIN public.evm_sweep_items AS item
        ON item.id = NEW.evm_sweep_item_id
       AND item.session_id = session.id
       AND item.project_id = session.project_id
       AND item.blockchain_id = session.blockchain_id
       AND item.chain_asset_id = session.chain_asset_id
      JOIN public.evm_sweep_fee_reservations AS reservation
        ON reservation.id = NEW.fee_reservation_id
       AND reservation.evm_sweep_item_id = item.id
       AND reservation.project_id = item.project_id
       AND reservation.blockchain_id = item.blockchain_id
     WHERE session.id = NEW.session_id
       AND session.project_id = NEW.project_id
       AND session.blockchain_id = NEW.blockchain_id
       AND session.chain_asset_id = NEW.chain_asset_id
     FOR SHARE OF session, item, reservation;
    IF NOT FOUND OR current_session_status <> 'planned' OR
       current_item_status <> 'reserved' OR
       current_reservation_status <> 'active' OR
       current_plan_generation IS DISTINCT FROM NEW.plan_generation OR NOT (
           (
               NEW.kind = 'native_transfer' AND
               current_native_plan_id IS NOT DISTINCT FROM NEW.native_plan_id AND
               current_erc20_plan_id IS NULL
           ) OR (
               NEW.kind IN ('token_transfer','gas_top_up') AND
               current_native_plan_id IS NULL AND
               current_erc20_plan_id IS NOT DISTINCT FROM NEW.erc20_plan_id
           )
       ) THEN
        RAISE EXCEPTION 'EVM sweep leg execution must match its active exact reserved plan'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.kind IN ('token_transfer','gas_top_up') THEN
        -- The family decides whether addresses compare case-insensitively.
        -- Migration 33 case-folded BOTH sides, which is symmetric and so still
        -- matched -- but it made the comparison case-INSENSITIVE on base58check,
        -- where two addresses differing only in case are two different
        -- addresses. This pairing is what stops a token leg being signed by the
        -- treasury key and a top-up by the deposit key, so it must mean exactly
        -- what it says.
        SELECT runtime.namespace INTO leg_namespace
          FROM public.chain_runtime_identities AS runtime
         WHERE runtime.blockchain_id = NEW.blockchain_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep leg execution requires a runtime identity for the network'
                USING ERRCODE = '23503';
        END IF;
        IF leg_namespace = 'eip155' THEN
            folds_case := TRUE;
        ELSIF leg_namespace = 'tron' THEN
            folds_case := FALSE;
        ELSE
            RAISE EXCEPTION 'EVM sweep leg execution does not support namespace %', leg_namespace
                USING ERRCODE = '55000';
        END IF;

        SELECT plan.source_address, plan.treasury_address
          INTO plan_source_address, plan_treasury_address
          FROM public.evm_sweep_erc20_plans AS plan
         WHERE plan.id = NEW.erc20_plan_id
           AND plan.blockchain_id = NEW.blockchain_id
         FOR SHARE OF plan;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep leg execution references no ERC-20 plan'
                USING ERRCODE = '23503';
        END IF;

        -- The address pairing the dropped foreign key used to enforce, now
        -- branched by kind. A token transfer moves the token from the source
        -- to the treasury; a gas top-up moves native the other way.
        IF NEW.kind = 'token_transfer' AND (
               (CASE WHEN folds_case THEN lower(NEW.source_address)
                     ELSE NEW.source_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_source_address)
                     ELSE plan_source_address END) OR
               (CASE WHEN folds_case THEN lower(NEW.destination_address)
                     ELSE NEW.destination_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_treasury_address)
                     ELSE plan_treasury_address END)
           ) THEN
            RAISE EXCEPTION 'EVM sweep token transfer must run from the planned source to the planned treasury'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.kind = 'gas_top_up' AND (
               (CASE WHEN folds_case THEN lower(NEW.source_address)
                     ELSE NEW.source_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_treasury_address)
                     ELSE plan_treasury_address END) OR
               (CASE WHEN folds_case THEN lower(NEW.destination_address)
                     ELSE NEW.destination_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_source_address)
                     ELSE plan_source_address END)
           ) THEN
            RAISE EXCEPTION 'EVM sweep gas top-up must run from the planned treasury to the planned source'
                USING ERRCODE = '23514';
        END IF;

        SELECT count(*) INTO plan_leg_count
          FROM public.evm_sweep_erc20_plan_legs AS leg
         WHERE leg.erc20_plan_id = NEW.erc20_plan_id
           AND leg.blockchain_id = NEW.blockchain_id;

        -- A single-leg plan has no top-up, so a top-up execution against it
        -- would be funding nobody's shortfall.
        IF NEW.kind = 'gas_top_up' AND plan_leg_count <> 2 THEN
            RAISE EXCEPTION 'EVM sweep gas top-up requires a two-leg plan'
                USING ERRCODE = '23514';
        END IF;

        -- Ordering. The token transfer spends the gas the top-up delivers, so
        -- it may not be created until that top-up has actually landed and
        -- settled. Anything weaker sends a transaction the source cannot pay
        -- for: it reverts, the fee is spent, and nothing is swept.
        IF NEW.kind = 'token_transfer' AND plan_leg_count = 2 THEN
            SELECT leg.id INTO top_up_leg_id
              FROM public.evm_sweep_erc20_plan_legs AS leg
             WHERE leg.erc20_plan_id = NEW.erc20_plan_id
               AND leg.blockchain_id = NEW.blockchain_id
               AND leg.kind = 'gas_top_up';
            IF top_up_leg_id IS NULL THEN
                RAISE EXCEPTION 'EVM sweep two-leg plan is missing its gas top-up leg'
                    USING ERRCODE = '23514';
            END IF;
            SELECT count(*) INTO settled_top_up_count
              FROM public.evm_sweep_leg_executions AS top_up
             WHERE top_up.erc20_plan_leg_id = top_up_leg_id
               AND top_up.erc20_plan_id = NEW.erc20_plan_id
               AND top_up.blockchain_id = NEW.blockchain_id
               AND top_up.fee_reservation_id = NEW.fee_reservation_id
               AND top_up.status = 'settled';
            IF settled_top_up_count <> 1 THEN
                RAISE EXCEPTION 'EVM sweep token transfer requires its gas top-up to be settled first'
                    USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;

    RETURN NEW;
END;
$$;
