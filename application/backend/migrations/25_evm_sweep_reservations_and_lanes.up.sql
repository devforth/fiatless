BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 25 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

LOCK TABLE public.evm_sweep_sessions, public.evm_sweep_items
    IN SHARE ROW EXCLUSIVE MODE;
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
        RAISE EXCEPTION 'cannot apply migration 25 while EVM sweep capability is enabled'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

ALTER TABLE public.evm_sweep_sessions
    ADD COLUMN cancelled_by VARCHAR(255),
    ADD COLUMN cancel_reason_code VARCHAR(100),
    ADD COLUMN cancelled_at TIMESTAMPTZ(6),
    DROP CONSTRAINT evm_sweep_sessions_status_check,
    ADD CONSTRAINT evm_sweep_sessions_status_check
        CHECK (status IN ('queued','planning','planned','failed','cancelled')),
    ADD CONSTRAINT ck_evm_sweep_sessions_cancellation CHECK (
        (
            status = 'cancelled' AND
            cancelled_by IS NOT NULL AND btrim(cancelled_by) <> '' AND
            cancel_reason_code = 'cancelled_before_sign' AND
            cancelled_at IS NOT NULL AND
            cancelled_at >= created_at AND updated_at >= cancelled_at AND
            lease_owner IS NULL AND lease_acquired_at IS NULL AND lease_expires_at IS NULL
        ) OR (
            status <> 'cancelled' AND
            cancelled_by IS NULL AND cancel_reason_code IS NULL AND cancelled_at IS NULL
        )
    );

ALTER TABLE public.evm_sweep_items
    DROP CONSTRAINT evm_sweep_items_status_check,
    ADD CONSTRAINT evm_sweep_items_status_check
        CHECK (status IN ('queued','reserved','skipped','cancelled')),
    ADD CONSTRAINT uq_evm_sweep_items_id_project_network
        UNIQUE (id, project_id, blockchain_id);

DROP INDEX public.uq_evm_sweep_items_active_lane;
CREATE UNIQUE INDEX uq_evm_sweep_items_active_lane
    ON public.evm_sweep_items (blockchain_id, source_address)
    WHERE status IN ('queued','reserved');

CREATE TABLE public.evm_sweep_fee_reservations (
    id UUID PRIMARY KEY,
    evm_sweep_item_id UUID NOT NULL,
    project_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    native_chain_asset_id UUID NOT NULL,
    project_asset_account_id UUID NOT NULL,
    native_plan_id UUID,
    erc20_plan_id UUID,
    plan_generation BIGINT NOT NULL CHECK (plan_generation > 0),
    amount NUMERIC NOT NULL CHECK (
        amount > 0 AND amount::text NOT IN ('NaN','Infinity','-Infinity')
    ),
    raw_amount TEXT NOT NULL CHECK (
        btrim(raw_amount) <> '' AND raw_amount = amount::text
    ),
    reservation_token UUID NOT NULL UNIQUE,
    reserved_by VARCHAR(255) NOT NULL CHECK (btrim(reserved_by) <> ''),
    status VARCHAR(16) NOT NULL DEFAULT 'active'
        CHECK (status IN ('active','released')),
    release_reason_code VARCHAR(100),
    released_by VARCHAR(255),
    terminal_at TIMESTAMPTZ(6),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_evm_sweep_fee_reservations_item UNIQUE (evm_sweep_item_id),
    CONSTRAINT fk_evm_sweep_fee_reservations_item
        FOREIGN KEY (evm_sweep_item_id, project_id, blockchain_id)
        REFERENCES public.evm_sweep_items(id, project_id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_fee_reservations_native_asset
        FOREIGN KEY (native_chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_fee_reservations_account
        FOREIGN KEY (
            project_asset_account_id, project_id, blockchain_id, native_chain_asset_id
        )
        REFERENCES public.project_asset_accounts(
            id, project_id, blockchain_id, chain_asset_id
        )
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_fee_reservations_native_plan
        FOREIGN KEY (native_plan_id)
        REFERENCES public.evm_sweep_native_plans(id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_fee_reservations_erc20_plan
        FOREIGN KEY (erc20_plan_id)
        REFERENCES public.evm_sweep_erc20_plans(id)
        ON DELETE RESTRICT,
    CONSTRAINT ck_evm_sweep_fee_reservations_plan CHECK (
        (native_plan_id IS NOT NULL) <> (erc20_plan_id IS NOT NULL)
    ),
    CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle CHECK (
        (
            status = 'active' AND
            release_reason_code IS NULL AND released_by IS NULL AND terminal_at IS NULL
        ) OR (
            status = 'released' AND
            release_reason_code = 'session_cancelled' AND
            released_by IS NOT NULL AND btrim(released_by) <> '' AND
            terminal_at IS NOT NULL AND updated_at >= terminal_at
        )
    ),
    CHECK (terminal_at IS NULL OR terminal_at >= created_at),
    CHECK (updated_at >= created_at)
);

CREATE INDEX idx_evm_sweep_fee_reservations_account_active
    ON public.evm_sweep_fee_reservations(
        project_asset_account_id, created_at, id
    )
    WHERE status = 'active';

CREATE VIEW public.active_project_asset_holds AS
SELECT reservation.project_asset_account_id,
       reservation.project_id,
       reservation.blockchain_id,
       reservation.chain_asset_id,
       reservation.amount,
       reservation.raw_amount,
       'withdrawal'::text AS hold_kind,
       reservation.id AS hold_id,
       reservation.withdrawal_id AS owner_id,
       reservation.created_at
  FROM public.withdrawal_reservations AS reservation
 WHERE reservation.status = 'active'
UNION ALL
SELECT reservation.project_asset_account_id,
       reservation.project_id,
       reservation.blockchain_id,
       reservation.native_chain_asset_id AS chain_asset_id,
       reservation.amount,
       reservation.raw_amount,
       'evm_sweep_fee'::text AS hold_kind,
       reservation.id AS hold_id,
       reservation.evm_sweep_item_id AS owner_id,
       reservation.created_at
  FROM public.evm_sweep_fee_reservations AS reservation
 WHERE reservation.status = 'active';

CREATE FUNCTION public.acquire_evm_address_lane_lock(
    checked_blockchain_id UUID,
    checked_address TEXT
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    IF checked_blockchain_id IS NULL OR checked_address IS NULL OR
       checked_address <> lower(checked_address) OR
       checked_address !~ '^0x[0-9a-f]{40}$' OR
       checked_address = '0x0000000000000000000000000000000000000000' THEN
        RAISE EXCEPTION 'invalid EVM outbound address lane identity'
            USING ERRCODE = '23514';
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended(
        'evm-outbound-lane:' || checked_blockchain_id::text || ':' || checked_address,
        0
    ));
END;
$$;

CREATE VIEW public.active_evm_address_lanes AS
SELECT DISTINCT lane.blockchain_id, lane.address, lane.owner_kind, lane.owner_id
  FROM (
        SELECT withdrawal.blockchain_id,
               lower(signer.main_address) AS address,
               'withdrawal'::text AS owner_kind,
               withdrawal.id AS owner_id
          FROM public.withdrawals AS withdrawal
          JOIN public.chain_signer_bindings AS signer
            ON signer.blockchain_id = withdrawal.blockchain_id
         WHERE withdrawal.status = 'signing'
        UNION ALL
        SELECT allocation.blockchain_id,
               allocation.address,
               'withdrawal'::text AS owner_kind,
               allocation.withdrawal_id AS owner_id
          FROM public.evm_nonce_allocations AS allocation
         WHERE allocation.status IN (
             'allocated','signed','broadcast','reconciliation_required'
         )
        UNION ALL
        SELECT reservation.blockchain_id,
               plan.source_address,
               'sweep'::text AS owner_kind,
               reservation.evm_sweep_item_id AS owner_id
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_native_plans AS plan
            ON plan.id = reservation.native_plan_id
         WHERE reservation.status = 'active'
        UNION ALL
        SELECT reservation.blockchain_id,
               leg.from_address,
               'sweep'::text AS owner_kind,
               reservation.evm_sweep_item_id AS owner_id
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_erc20_plan_legs AS leg
            ON leg.erc20_plan_id = reservation.erc20_plan_id
         WHERE reservation.status = 'active'
  ) AS lane;

CREATE FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep sessions cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('failed','cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep sessions are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NEW.status = 'cancelled' AND
       OLD.status NOT IN ('queued','planning','planned') THEN
        RAISE EXCEPTION 'invalid EVM sweep session cancellation transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_sessions_pre_sign_lifecycle_guard
BEFORE UPDATE OR DELETE ON public.evm_sweep_sessions
FOR EACH ROW
EXECUTE FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle();

CREATE FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep items cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.deposit_wallet_id IS DISTINCT FROM OLD.deposit_wallet_id OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.derivation_path IS DISTINCT FROM OLD.derivation_path OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep item identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('skipped','cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep items are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('reserved','skipped','cancelled')) OR
        (OLD.status = 'reserved' AND NEW.status = 'cancelled')
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep item status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_items_pre_sign_lifecycle_guard
BEFORE UPDATE OR DELETE ON public.evm_sweep_items
FOR EACH ROW
EXECUTE FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle();

CREATE FUNCTION public.validate_new_evm_sweep_fee_reservation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
DECLARE
    item_status TEXT;
    session_status TEXT;
    account_status TEXT;
    native_decimals INTEGER;
    expected_atomic NUMERIC;
    lane_address TEXT;
    lane_count INTEGER := 0;
    posted_balance NUMERIC;
    held_balance NUMERIC;
BEGIN
    IF NEW.status <> 'active' THEN
        RAISE EXCEPTION 'new EVM sweep fee reservation must be active'
            USING ERRCODE = '23514';
    END IF;

    SELECT item.status, session.status
      INTO item_status, session_status
      FROM public.evm_sweep_items AS item
      JOIN public.evm_sweep_sessions AS session ON session.id = item.session_id
     WHERE item.id = NEW.evm_sweep_item_id
       AND item.project_id = NEW.project_id
       AND item.blockchain_id = NEW.blockchain_id
     FOR SHARE OF item, session;
    IF NOT FOUND OR item_status NOT IN ('queued','reserved') OR
       session_status <> 'planned' THEN
        RAISE EXCEPTION 'EVM sweep fee reservation requires one planned active item'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.native_plan_id IS NOT NULL THEN
        SELECT plan.maximum_fee_atomic, asset.decimals
          INTO expected_atomic, native_decimals
          FROM public.evm_sweep_native_plans AS plan
          JOIN public.chain_assets AS asset
            ON asset.id = plan.chain_asset_id
           AND asset.blockchain_id = plan.blockchain_id
         WHERE plan.id = NEW.native_plan_id
           AND plan.evm_sweep_item_id = NEW.evm_sweep_item_id
           AND plan.blockchain_id = NEW.blockchain_id
           AND plan.chain_asset_id = NEW.native_chain_asset_id
           AND plan.plan_generation = NEW.plan_generation
           AND plan.outcome = 'native_transfer'
           AND asset.standard = 'native'
           AND asset.amount_model = 'atomic_integer'
           AND asset.decimals BETWEEN 0 AND 255
           AND NOT EXISTS (
               SELECT 1
                 FROM public.evm_sweep_native_plans AS newer
                WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                  AND newer.plan_generation > plan.plan_generation
           )
         FOR SHARE OF plan, asset;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep fee reservation native plan provenance is invalid'
                USING ERRCODE = '23514';
        END IF;
        FOR lane_address IN
            SELECT plan.source_address
              FROM public.evm_sweep_native_plans AS plan
             WHERE plan.id = NEW.native_plan_id
        LOOP
            lane_count := lane_count + 1;
            PERFORM public.acquire_evm_address_lane_lock(
                NEW.blockchain_id, lane_address
            );
            IF EXISTS (
                SELECT 1
                  FROM public.active_evm_address_lanes AS lane
                 WHERE lane.blockchain_id = NEW.blockchain_id
                   AND lane.address = lane_address
            ) THEN
                RAISE EXCEPTION 'EVM address lane is already active'
                    USING ERRCODE = '40001';
            END IF;
        END LOOP;
    ELSE
        SELECT plan.aggregate_maximum_fee_atomic, asset.decimals
          INTO expected_atomic, native_decimals
          FROM public.evm_sweep_erc20_plans AS plan
          JOIN public.chain_assets AS asset
            ON asset.id = plan.native_chain_asset_id
           AND asset.blockchain_id = plan.blockchain_id
         WHERE plan.id = NEW.erc20_plan_id
           AND plan.evm_sweep_item_id = NEW.evm_sweep_item_id
           AND plan.blockchain_id = NEW.blockchain_id
           AND plan.native_chain_asset_id = NEW.native_chain_asset_id
           AND plan.plan_generation = NEW.plan_generation
           AND plan.outcome = 'token_transfer'
           AND asset.standard = 'native'
           AND asset.amount_model = 'atomic_integer'
           AND asset.decimals BETWEEN 0 AND 255
           AND NOT EXISTS (
               SELECT 1
                 FROM public.evm_sweep_erc20_plans AS newer
                WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                  AND newer.plan_generation > plan.plan_generation
           )
         FOR SHARE OF plan, asset;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep fee reservation ERC-20 plan provenance is invalid'
                USING ERRCODE = '23514';
        END IF;
        FOR lane_address IN
            SELECT DISTINCT leg.from_address
              FROM public.evm_sweep_erc20_plan_legs AS leg
             WHERE leg.erc20_plan_id = NEW.erc20_plan_id
             ORDER BY leg.from_address
        LOOP
            lane_count := lane_count + 1;
            PERFORM public.acquire_evm_address_lane_lock(
                NEW.blockchain_id, lane_address
            );
            IF EXISTS (
                SELECT 1
                  FROM public.active_evm_address_lanes AS lane
                 WHERE lane.blockchain_id = NEW.blockchain_id
                   AND lane.address = lane_address
            ) THEN
                RAISE EXCEPTION 'EVM address lane is already active'
                    USING ERRCODE = '40001';
            END IF;
        END LOOP;
    END IF;

    IF lane_count = 0 OR
       NEW.amount * power(10::numeric, native_decimals) IS DISTINCT FROM expected_atomic OR
       NEW.raw_amount IS DISTINCT FROM NEW.amount::text THEN
        RAISE EXCEPTION 'EVM sweep fee reservation amount does not match exact plan maximum'
            USING ERRCODE = '23514';
    END IF;

    SELECT account.status
      INTO account_status
      FROM public.project_asset_accounts AS account
     WHERE account.id = NEW.project_asset_account_id
       AND account.project_id = NEW.project_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.native_chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'active' THEN
        RAISE EXCEPTION 'EVM sweep fee reservation requires an active native asset account'
            USING ERRCODE = '23514';
    END IF;

    SELECT COALESCE(SUM(
               CASE WHEN posting.direction = 'credit'
                    THEN posting.amount ELSE -posting.amount END
           ), 0)
      INTO posted_balance
      FROM public.project_asset_postings AS posting
     WHERE posting.project_asset_account_id = NEW.project_asset_account_id;
    SELECT COALESCE(SUM(hold.amount), 0)
      INTO held_balance
      FROM public.active_project_asset_holds AS hold
     WHERE hold.project_asset_account_id = NEW.project_asset_account_id;
    IF posted_balance - held_balance < NEW.amount THEN
        RAISE EXCEPTION 'insufficient confirmed project asset balance for reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_fee_reservations_insert_guard
BEFORE INSERT ON public.evm_sweep_fee_reservations
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_evm_sweep_fee_reservation();

CREATE FUNCTION public.protect_evm_sweep_fee_reservation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
DECLARE
    locked_account UUID;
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
    IF OLD.status = 'released' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep fee reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'active EVM sweep fee reservations change only by release'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'active' AND NEW.status = 'released' AND
        NEW.release_reason_code = 'session_cancelled' AND
        NEW.released_by IS NOT NULL AND btrim(NEW.released_by) <> '' AND
        NEW.terminal_at IS NOT NULL
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep fee reservation transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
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
$$;

CREATE TRIGGER evm_sweep_fee_reservations_lifecycle_guard
BEFORE UPDATE OR DELETE ON public.evm_sweep_fee_reservations
FOR EACH ROW
EXECUTE FUNCTION public.protect_evm_sweep_fee_reservation();

CREATE OR REPLACE FUNCTION public.validate_new_withdrawal_reservation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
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
      FROM public.withdrawals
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

    SELECT account.status
      INTO account_status
      FROM public.project_asset_accounts AS account
     WHERE account.id = NEW.project_asset_account_id
       AND account.project_id = NEW.project_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'active' THEN
        RAISE EXCEPTION 'withdrawal reservation requires an active matching project asset account'
            USING ERRCODE = '23514';
    END IF;

    PERFORM public.validate_outbound_exact_asset_amount(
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
          FROM public.chain_assets
         WHERE id = NEW.chain_asset_id
           AND blockchain_id = NEW.blockchain_id;
        IF asset_standard IS DISTINCT FROM 'native' THEN
            RAISE EXCEPTION 'network-fee reservation must use the network native asset'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT COALESCE(SUM(
               CASE WHEN posting.direction = 'credit'
                    THEN posting.amount ELSE -posting.amount END
           ), 0)
     INTO posted_balance
      FROM public.project_asset_postings AS posting
     WHERE posting.project_asset_account_id = NEW.project_asset_account_id;
    SELECT COALESCE(SUM(hold.amount), 0)
      INTO reserved_balance
      FROM public.active_project_asset_holds AS hold
     WHERE hold.project_asset_account_id = NEW.project_asset_account_id;
    IF posted_balance - reserved_balance < NEW.amount THEN
        RAISE EXCEPTION 'insufficient confirmed project asset balance for reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_project_asset_account()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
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
        SELECT COALESCE(SUM(
                   CASE WHEN direction = 'credit' THEN amount ELSE -amount END
               ), 0)
          INTO posting_balance
          FROM public.project_asset_postings
         WHERE project_asset_account_id = OLD.id;
        SELECT COALESCE(SUM(amount), 0)
          INTO reserved_balance
          FROM public.active_project_asset_holds
         WHERE project_asset_account_id = OLD.id;
        IF posting_balance <> 0 OR reserved_balance <> 0 THEN
            RAISE EXCEPTION 'project asset account must have zero posted and reserved balance before closing'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

-- The migration-8 trigger keeps its identity; CREATE OR REPLACE above updates
-- the shared-hold calculation without introducing trigger-order ambiguity.

CREATE FUNCTION public.assert_evm_sweep_reservation_consistency(
    checked_session_id UUID
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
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
         WHERE item.session_id = checked_session_id
           AND (item.status = 'reserved') IS DISTINCT FROM EXISTS (
               SELECT 1
                 FROM public.evm_sweep_fee_reservations AS reservation
                WHERE reservation.evm_sweep_item_id = item.id
                  AND reservation.status = 'active'
           )
    ) THEN
        RAISE EXCEPTION 'reserved EVM sweep item and active fee hold must exist together'
            USING ERRCODE = '23514';
    END IF;

    IF session_status = 'cancelled' AND (
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_items AS item
             WHERE item.session_id = checked_session_id
               AND item.status NOT IN ('skipped','cancelled')
        ) OR EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
              JOIN public.evm_sweep_items AS item
                ON item.id = reservation.evm_sweep_item_id
             WHERE item.session_id = checked_session_id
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
         WHERE item.session_id = checked_session_id
           AND (
               (reservation.status = 'active' AND (
                    item.status <> 'reserved' OR session_status <> 'planned'
               )) OR
               (reservation.status = 'released' AND (
                    item.status <> 'cancelled' OR session_status <> 'cancelled' OR
                    reservation.release_reason_code <> 'session_cancelled' OR
                    reservation.released_by IS DISTINCT FROM session_cancelled_by OR
                    reservation.terminal_at > session_cancelled_at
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
         WHERE item.session_id = checked_session_id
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
        RAISE EXCEPTION 'EVM sweep fee reservation no longer matches its exact greatest plan'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

CREATE FUNCTION public.check_evm_sweep_reservation_consistency()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
DECLARE
    checked_session_id UUID;
BEGIN
    IF TG_TABLE_NAME = 'evm_sweep_sessions' THEN
        checked_session_id := NEW.id;
    ELSIF TG_TABLE_NAME = 'evm_sweep_items' THEN
        checked_session_id := NEW.session_id;
    ELSIF TG_TABLE_NAME = 'evm_sweep_fee_reservations' THEN
        SELECT item.session_id
          INTO checked_session_id
          FROM public.evm_sweep_items AS item
         WHERE item.id = NEW.evm_sweep_item_id;
    ELSIF TG_TABLE_NAME = 'evm_sweep_erc20_plan_legs' THEN
        SELECT item.session_id
          INTO checked_session_id
          FROM public.evm_sweep_erc20_plans AS plan
          JOIN public.evm_sweep_items AS item
            ON item.id = plan.evm_sweep_item_id
         WHERE plan.id = NEW.erc20_plan_id;
    ELSE
        SELECT item.session_id
          INTO checked_session_id
          FROM public.evm_sweep_items AS item
         WHERE item.id = NEW.evm_sweep_item_id;
    END IF;
    PERFORM public.assert_evm_sweep_reservation_consistency(checked_session_id);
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

CREATE CONSTRAINT TRIGGER evm_sweep_sessions_reservation_consistency
AFTER INSERT OR UPDATE ON public.evm_sweep_sessions
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_items_reservation_consistency
AFTER INSERT OR UPDATE ON public.evm_sweep_items
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_fee_reservations_consistency
AFTER INSERT OR UPDATE ON public.evm_sweep_fee_reservations
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_native_plans_reservation_consistency
AFTER INSERT ON public.evm_sweep_native_plans
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_erc20_plans_reservation_consistency
AFTER INSERT ON public.evm_sweep_erc20_plans
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_erc20_plan_legs_reservation_consistency
AFTER INSERT ON public.evm_sweep_erc20_plan_legs
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

REVOKE ALL PRIVILEGES ON TABLE
    public.evm_sweep_fee_reservations,
    public.active_project_asset_holds,
    public.active_evm_address_lanes
FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;
REVOKE ALL PRIVILEGES ON FUNCTION
    public.acquire_evm_address_lane_lock(UUID, TEXT),
    public.protect_evm_sweep_session_pre_sign_lifecycle(),
    public.protect_evm_sweep_item_pre_sign_lifecycle(),
    public.validate_new_evm_sweep_fee_reservation(),
    public.protect_evm_sweep_fee_reservation(),
    public.assert_evm_sweep_reservation_consistency(UUID),
    public.check_evm_sweep_reservation_consistency()
FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;

GRANT SELECT ON TABLE
    public.active_project_asset_holds,
    public.active_evm_address_lanes
TO fiatless_runtime;

GRANT SELECT ON TABLE
    public.evm_sweep_fee_reservations,
    public.active_project_asset_holds,
    public.active_evm_address_lanes,
    public.project_asset_accounts,
    public.project_asset_postings
TO fiatless_sweep_writer;

GRANT INSERT (
    id, evm_sweep_item_id, project_id, blockchain_id,
    native_chain_asset_id, project_asset_account_id,
    native_plan_id, erc20_plan_id, plan_generation,
    amount, raw_amount, reservation_token, reserved_by,
    status, created_at, updated_at
) ON public.evm_sweep_fee_reservations TO fiatless_sweep_writer;
GRANT UPDATE (
    status, release_reason_code, released_by, terminal_at, updated_at
) ON public.evm_sweep_fee_reservations TO fiatless_sweep_writer;
GRANT UPDATE (cancelled_by, cancel_reason_code, cancelled_at)
    ON public.evm_sweep_sessions TO fiatless_sweep_writer;
GRANT UPDATE (id) ON public.project_asset_accounts TO fiatless_sweep_writer;
GRANT EXECUTE ON FUNCTION
    public.acquire_evm_address_lane_lock(UUID, TEXT)
TO fiatless_sweep_writer;
GRANT EXECUTE ON FUNCTION
    public.assert_evm_sweep_reservation_consistency(UUID)
TO fiatless_sweep_writer;

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard
BEFORE UPDATE ON public.project_asset_accounts
FOR EACH STATEMENT
EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

COMMIT;
