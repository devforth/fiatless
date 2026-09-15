BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 27 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 27 — a sweep leg that cost nothing settles like any other.
--
-- Version 26 gave a free Tron transaction its fee of zero. Settlement then
-- met the next fence down: the sweep lane records each leg's fee in
-- evm_sweep_fee_settlements against the project_asset_postings row ingestion
-- wrote for the fee effect, and closes the shared hold as `consumed` with that
-- posting. A zero fee has no effect, so no posting, so no settlement row and
-- no way to close the hold -- the first free sweep on Nile (2026-09-14) sat in
-- `broadcast` with its item reserved and its hold active while the settlement
-- task reported success ("the next pass settles") on every cycle.
--
-- The invariant the parent-consistency barrier enforces stays exactly as it
-- is: a hold is CONSUMED exactly when every planned leg has charged its fee.
-- A fee of zero is a charged fee. What changes is only that zero has no
-- posting to point at:
--
--   * evm_sweep_fee_settlements.project_asset_posting_id may be NULL, and
--     exactly when the amount is zero; the settlement trigger accepts that
--     row and still checks the hold, the leg and the ceiling. The UNIQUE on
--     the column ignores NULLs, so several free legs stay distinct by leg.
--   * a hold whose every leg settled at zero is consumed with no posting:
--     the lifecycle CHECK and the reservation trigger admit a NULL
--     settlement_posting_id on `consumed` only when the hold's settled total
--     is zero; a hold that charged anything still names one of its own fee
--     settlements' postings.
--
-- Withdrawals need no schema change: their fee hold's release reason is free
-- text, and outbound settlement now releases it as `fee_not_charged`.
ALTER TABLE evm_sweep_fee_settlements
    ALTER COLUMN project_asset_posting_id DROP NOT NULL;

ALTER TABLE evm_sweep_fee_settlements
    ADD CONSTRAINT ck_evm_sweep_fee_settlements_posting_matches_amount
    CHECK (
        (amount > 0 AND project_asset_posting_id IS NOT NULL)
        OR (amount = 0 AND project_asset_posting_id IS NULL)
    );

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_fee_settlement()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    posting_direction TEXT;
    posting_account UUID;
    posting_asset UUID;
    posting_role TEXT;
    posting_amount NUMERIC;
    hold_account UUID;
    hold_asset UUID;
    hold_amount NUMERIC;
    hold_status TEXT;
    settled_total NUMERIC;
    execution_status TEXT;
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        RAISE EXCEPTION 'EVM sweep fee settlements are immutable'
            USING ERRCODE = '55000';
    END IF;

    SELECT reservation.project_asset_account_id, reservation.native_chain_asset_id,
           reservation.amount, reservation.status
      INTO hold_account, hold_asset, hold_amount, hold_status
      FROM public.evm_sweep_fee_reservations AS reservation
     WHERE reservation.id = NEW.fee_reservation_id
       AND reservation.project_id = NEW.project_id
       AND reservation.blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep fee settlement references no fee reservation'
            USING ERRCODE = '23503';
    END IF;
    -- A hold that has already gone terminal cannot acquire another leg's fee.
    IF hold_status <> 'active' THEN
        RAISE EXCEPTION 'EVM sweep fee settlement requires an active fee reservation'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.status INTO execution_status
      FROM public.evm_sweep_leg_executions AS execution
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.fee_reservation_id = NEW.fee_reservation_id;
    IF NOT FOUND OR execution_status NOT IN ('broadcast','settled') THEN
        RAISE EXCEPTION 'EVM sweep fee settlement requires a broadcast leg of its own hold'
            USING ERRCODE = '23514';
    END IF;

    -- A leg that cost nothing has no fee effect and so no posting to name
    -- (migration 27): the row records the zero it charged and nothing else.
    IF NEW.project_asset_posting_id IS NULL THEN
        IF NEW.amount <> 0 THEN
            RAISE EXCEPTION 'EVM sweep fee settlement without a posting must charge nothing'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT posting.direction, posting.project_asset_account_id,
               posting.chain_asset_id, posting.role, posting.amount
          INTO posting_direction, posting_account, posting_asset,
               posting_role, posting_amount
          FROM public.project_asset_postings AS posting
         WHERE posting.id = NEW.project_asset_posting_id;
        IF NOT FOUND OR
           posting_direction <> 'debit' OR
           posting_role <> 'network_fee' OR
           posting_account IS DISTINCT FROM hold_account OR
           posting_asset IS DISTINCT FROM hold_asset OR
           posting_amount IS DISTINCT FROM NEW.amount THEN
            RAISE EXCEPTION 'EVM sweep fee settlement requires the exact native-fee debit on its hold account'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    -- The aggregate ceiling. Each leg alone may be well within the hold while
    -- the pair exceeds it, and that is precisely the overspend to refuse.
    SELECT COALESCE(sum(settlement.amount), 0) INTO settled_total
      FROM public.evm_sweep_fee_settlements AS settlement
     WHERE settlement.fee_reservation_id = NEW.fee_reservation_id;
    IF settled_total + NEW.amount > hold_amount THEN
        RAISE EXCEPTION 'EVM sweep fee settlements exceed their reserved maximum'
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$function$;

ALTER TABLE evm_sweep_fee_reservations
    DROP CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle;

ALTER TABLE evm_sweep_fee_reservations
    ADD CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle
    CHECK (((((status)::text = 'active'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NULL) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'released'::text) AND (release_reason_code IS NOT NULL) AND ((release_reason_code)::text = ANY ((ARRAY['session_cancelled'::character varying, 'expired_without_inclusion'::character varying, 'preparation_attempts_exhausted'::character varying])::text[])) AND (released_by IS NOT NULL) AND (btrim((released_by)::text) <> ''::text) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at) AND (settlement_posting_id IS NULL)) OR (((status)::text = 'consumed'::text) AND (release_reason_code IS NULL) AND (released_by IS NULL) AND (terminal_at IS NOT NULL) AND (updated_at >= terminal_at))));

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
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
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
                'preparation_attempts_exhausted'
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

DO $proof$
DECLARE
    definition TEXT;
BEGIN
    IF (SELECT is_nullable FROM information_schema.columns
         WHERE table_schema = 'public' AND table_name = 'evm_sweep_fee_settlements'
           AND column_name = 'project_asset_posting_id') <> 'YES' THEN
        RAISE EXCEPTION 'migration 27 left the fee settlement posting NOT NULL' USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
                    WHERE conname = 'ck_evm_sweep_fee_settlements_posting_matches_amount' AND contype = 'c') THEN
        RAISE EXCEPTION 'migration 27 did not install the posting/amount pairing' USING ERRCODE = '23514';
    END IF;
    SELECT pg_get_constraintdef(oid) INTO definition FROM pg_constraint
     WHERE conname = 'ck_evm_sweep_fee_reservations_lifecycle' AND contype = 'c';
    IF definition IS NULL OR definition LIKE '%(settlement_posting_id IS NOT NULL)%'
       OR definition NOT LIKE '%expired_without_inclusion%' THEN
        RAISE EXCEPTION 'the fee reservation lifecycle CHECK still demands a posting on consumed, or lost its released arm: %', definition
            USING ERRCODE = '23514';
    END IF;
    SELECT prosrc INTO definition FROM pg_proc WHERE proname = 'protect_evm_sweep_fee_settlement';
    IF definition NOT LIKE '%without a posting must charge nothing%'
       OR definition NOT LIKE '%requires the exact native-fee debit on its hold account%' THEN
        RAISE EXCEPTION 'the fee settlement trigger does not admit a zero without a posting beside the exact-debit rule'
            USING ERRCODE = '23514';
    END IF;
    SELECT prosrc INTO definition FROM pg_proc WHERE proname = 'protect_evm_sweep_fee_reservation';
    IF definition NOT LIKE '%THEN settled_total <> 0%' OR definition NOT LIKE '%ELSE completing_count <> 1%' THEN
        RAISE EXCEPTION 'the fee reservation trigger does not pair a missing posting with a zero total'
            USING ERRCODE = '23514';
    END IF;
END;
$proof$;

COMMIT;
