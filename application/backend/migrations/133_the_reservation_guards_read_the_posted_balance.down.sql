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

-- Rollback: the reservation guards and an account's closing sum the account's postings again.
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

CREATE OR REPLACE FUNCTION public.protect_project_asset_account()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
DECLARE
    posting_balance NUMERIC;
    reserved_balance NUMERIC;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'project asset accounts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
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
$function$
;

CREATE OR REPLACE FUNCTION public.validate_new_evm_sweep_fee_reservation()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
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
$function$
;

CREATE OR REPLACE FUNCTION public.validate_new_withdrawal_reservation()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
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
$function$
;

COMMIT;
