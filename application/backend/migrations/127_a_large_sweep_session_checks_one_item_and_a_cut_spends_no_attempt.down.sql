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

-- Rollback: every sweep write re-reads its whole session again, the window reads every queued item, and the two
-- no-send codes spend their attempt. The lock and the evidence guard are the previous head's.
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

CREATE OR REPLACE FUNCTION public.check_evm_sweep_reservation_consistency() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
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

CREATE OR REPLACE FUNCTION public.check_evm_sweep_execution_parent_consistency() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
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
    ELSIF TG_TABLE_NAME = 'evm_sweep_leg_executions' THEN
        checked_session_id := NEW.session_id;
    ELSE
        RAISE EXCEPTION 'unsupported EVM sweep execution consistency relation'
            USING ERRCODE = '55000';
    END IF;
    PERFORM public.assert_evm_sweep_execution_parent_consistency(
        checked_session_id
    );
    RETURN NULL;
END;
$$;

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
                                   'treasury_funds_insufficient') OR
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

DROP FUNCTION public.assert_evm_sweep_item_reservation_consistency(checked_session_id uuid, checked_item_id uuid);
DROP FUNCTION public.assert_evm_sweep_item_execution_parent_consistency(checked_session_id uuid, checked_item_id uuid);
DROP INDEX public.idx_evm_sweep_items_queued;
ALTER TABLE public.deposit_wallets ALTER COLUMN blockchain_id RESET (n_distinct);

COMMIT;
