BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 25 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Session/withdrawal barriers first stop both workflow families. Only then
-- take the shared account and evidence relations, so downgrade never holds a
-- fee row while waiting for a cancelling account lock or holds an account
-- while waiting for a withdrawal writer.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.withdrawals IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.project_asset_accounts IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_native_plans,
           public.evm_sweep_erc20_plans,
           public.evm_sweep_erc20_plan_legs,
           public.evm_sweep_fee_reservations,
           public.withdrawal_reservations
    IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.chain_asset_states, public.chain_runtime_identities
    IN SHARE ROW EXCLUSIVE MODE;

DO $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM public.chain_asset_states AS state
         WHERE state.sweep_enabled
           AND EXISTS (
               SELECT 1
                 FROM public.chain_runtime_identities AS runtime
                WHERE runtime.blockchain_id = state.blockchain_id
                  AND runtime.namespace = 'eip155'
           )
    ) THEN
        RAISE EXCEPTION 'cannot downgrade migration 25 while EVM sweep capability is enabled'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_fee_reservations) THEN
        RAISE EXCEPTION 'cannot downgrade migration 25 while sweep fee reservation evidence exists'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_items WHERE status = 'reserved') THEN
        RAISE EXCEPTION 'cannot downgrade migration 25 while reserved sweep items exist'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_sessions
         WHERE status = 'cancelled' OR cancelled_by IS NOT NULL OR
               cancel_reason_code IS NOT NULL OR cancelled_at IS NOT NULL
    ) THEN
        RAISE EXCEPTION 'cannot downgrade migration 25 while sweep cancellation evidence exists'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER IF EXISTS evm_sweep_native_plans_reservation_consistency
    ON public.evm_sweep_native_plans;
DROP TRIGGER IF EXISTS evm_sweep_erc20_plans_reservation_consistency
    ON public.evm_sweep_erc20_plans;
DROP TRIGGER IF EXISTS evm_sweep_erc20_plan_legs_reservation_consistency
    ON public.evm_sweep_erc20_plan_legs;
DROP TRIGGER IF EXISTS evm_sweep_fee_reservations_consistency
    ON public.evm_sweep_fee_reservations;
DROP TRIGGER IF EXISTS evm_sweep_items_reservation_consistency
    ON public.evm_sweep_items;
DROP TRIGGER IF EXISTS evm_sweep_sessions_reservation_consistency
    ON public.evm_sweep_sessions;

DROP TRIGGER IF EXISTS evm_sweep_fee_reservations_lifecycle_guard
    ON public.evm_sweep_fee_reservations;
DROP TRIGGER IF EXISTS evm_sweep_fee_reservations_insert_guard
    ON public.evm_sweep_fee_reservations;
DROP TRIGGER IF EXISTS evm_sweep_items_pre_sign_lifecycle_guard
    ON public.evm_sweep_items;
DROP TRIGGER IF EXISTS evm_sweep_sessions_pre_sign_lifecycle_guard
    ON public.evm_sweep_sessions;

DROP FUNCTION public.check_evm_sweep_reservation_consistency();
DROP FUNCTION public.assert_evm_sweep_reservation_consistency(UUID);
DROP FUNCTION public.protect_evm_sweep_fee_reservation();
DROP FUNCTION public.validate_new_evm_sweep_fee_reservation();
DROP FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle();
DROP FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle();

-- Restore the exact pre-25 money guards: migration 12's live signing-lease
-- check and migration 8's withdrawal-only hold projection.
CREATE OR REPLACE FUNCTION public.validate_new_withdrawal_reservation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    account_status VARCHAR(16);
    withdrawal_status VARCHAR(16);
    withdrawal_asset UUID;
    withdrawal_amount NUMERIC;
    current_fence BIGINT;
    current_owner VARCHAR(255);
    current_lease_expires_at TIMESTAMPTZ;
    asset_standard VARCHAR(32);
    posted_balance NUMERIC;
    reserved_balance NUMERIC;
BEGIN
    IF NEW.status <> 'active' THEN
        RAISE EXCEPTION 'new withdrawal reservation must be active'
            USING ERRCODE = '23514';
    END IF;
    SELECT status, chain_asset_id, amount, lease_fencing_token, lease_owner,
           lease_expires_at
      INTO withdrawal_status, withdrawal_asset, withdrawal_amount, current_fence,
           current_owner, current_lease_expires_at
      FROM withdrawals
     WHERE id = NEW.withdrawal_id
       AND project_id = NEW.project_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR withdrawal_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_owner IS DISTINCT FROM NEW.reserved_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'withdrawal reservation was attempted by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;
    SELECT status
      INTO account_status
      FROM project_asset_accounts
     WHERE id = NEW.project_asset_account_id
       AND project_id = NEW.project_id
       AND blockchain_id = NEW.blockchain_id
       AND chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'active' THEN
        RAISE EXCEPTION 'withdrawal reservation requires an active matching project asset account'
            USING ERRCODE = '23514';
    END IF;
    PERFORM validate_outbound_exact_asset_amount(
        NEW.chain_asset_id, NEW.blockchain_id, NEW.amount, NEW.raw_amount
    );
    IF NEW.purpose = 'principal' THEN
        IF NEW.chain_asset_id IS DISTINCT FROM withdrawal_asset OR
           NEW.amount IS DISTINCT FROM withdrawal_amount THEN
            RAISE EXCEPTION 'principal reservation must exactly match withdrawal asset and amount'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT standard
          INTO asset_standard
          FROM chain_assets
         WHERE id = NEW.chain_asset_id
           AND blockchain_id = NEW.blockchain_id;
        IF asset_standard IS DISTINCT FROM 'native' THEN
            RAISE EXCEPTION 'network-fee reservation must use the network native asset'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    SELECT COALESCE(
               SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0
           )
      INTO posted_balance
      FROM project_asset_postings
     WHERE project_asset_account_id = NEW.project_asset_account_id;
    SELECT COALESCE(SUM(amount), 0)
      INTO reserved_balance
      FROM withdrawal_reservations
     WHERE project_asset_account_id = NEW.project_asset_account_id
       AND status = 'active';
    IF posted_balance - reserved_balance < NEW.amount THEN
        RAISE EXCEPTION 'insufficient confirmed project asset balance for reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;
ALTER FUNCTION public.validate_new_withdrawal_reservation() RESET ALL;

CREATE OR REPLACE FUNCTION public.protect_project_asset_account()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    posting_balance NUMERIC;
    reserved_balance NUMERIC;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'project asset accounts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'project asset account identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'closed' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'closed project asset accounts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'active' AND NEW.status IN ('frozen', 'closed')) OR
        (OLD.status = 'frozen' AND NEW.status IN ('active', 'closed'))
    ) THEN
        RAISE EXCEPTION 'invalid project asset account status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status THEN
        IF NEW.lock_version <> OLD.lock_version + 1 THEN
            RAISE EXCEPTION 'project asset account status transition must increment lock_version exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lock_version IS DISTINCT FROM OLD.lock_version THEN
        RAISE EXCEPTION 'project asset account lock_version may change only with status'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'closed' THEN
        SELECT COALESCE(
                   SUM(CASE WHEN direction = 'credit' THEN amount ELSE -amount END), 0
               )
          INTO posting_balance
          FROM project_asset_postings
         WHERE project_asset_account_id = OLD.id;
        SELECT COALESCE(SUM(amount), 0)
          INTO reserved_balance
          FROM withdrawal_reservations
         WHERE project_asset_account_id = OLD.id AND status = 'active';
        IF posting_balance <> 0 OR reserved_balance <> 0 THEN
            RAISE EXCEPTION 'project asset account must have zero posted and reserved balance before closing'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;
ALTER FUNCTION public.protect_project_asset_account() RESET ALL;

REVOKE SELECT ON TABLE
    public.project_asset_accounts,
    public.project_asset_postings
FROM fiatless_sweep_writer;
REVOKE UPDATE (id) ON public.project_asset_accounts
    FROM fiatless_sweep_writer;
DROP TRIGGER IF EXISTS fiatless_sweep_writer_lock_ticket_guard
    ON public.project_asset_accounts;

DROP VIEW public.active_evm_address_lanes;
DROP VIEW public.active_project_asset_holds;
DROP FUNCTION public.acquire_evm_address_lane_lock(UUID, TEXT);
DROP TABLE public.evm_sweep_fee_reservations;

DROP INDEX public.uq_evm_sweep_items_active_lane;
CREATE UNIQUE INDEX uq_evm_sweep_items_active_lane
    ON public.evm_sweep_items (blockchain_id, source_address)
    WHERE status = 'queued';

ALTER TABLE public.evm_sweep_items
    DROP CONSTRAINT uq_evm_sweep_items_id_project_network,
    DROP CONSTRAINT evm_sweep_items_status_check,
    ADD CONSTRAINT evm_sweep_items_status_check
        CHECK (status IN ('queued','skipped','cancelled'));

ALTER TABLE public.evm_sweep_sessions
    DROP CONSTRAINT ck_evm_sweep_sessions_cancellation,
    DROP CONSTRAINT evm_sweep_sessions_status_check,
    ADD CONSTRAINT evm_sweep_sessions_status_check
        CHECK (status IN ('queued','planning','planned','failed')),
    DROP COLUMN cancelled_at,
    DROP COLUMN cancel_reason_code,
    DROP COLUMN cancelled_by;

COMMIT;
