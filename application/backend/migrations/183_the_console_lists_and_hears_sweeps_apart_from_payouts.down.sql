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

-- Rollback: version 182's console triggers and indexes. The lock and the evidence guard are the previous head's.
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

DROP TRIGGER withdrawals_internal_move_console_notify_update ON public.withdrawals;
DROP TRIGGER withdrawals_internal_move_console_notify ON public.withdrawals;
DROP TRIGGER withdrawals_console_notify_update ON public.withdrawals;
DROP TRIGGER withdrawals_console_notify ON public.withdrawals;

CREATE TRIGGER withdrawals_console_notify
    AFTER INSERT ON public.withdrawals
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER withdrawals_console_notify_update
    AFTER UPDATE OF status, chain_transaction_id, tx_hash, attempt_count, max_attempts,
                    next_attempt_at, last_attempt_at, last_error, failure_code, failure_message,
                    broadcast_at, completed_at
    ON public.withdrawals
    FOR EACH ROW
    WHEN ((OLD.status, OLD.chain_transaction_id, OLD.tx_hash, OLD.attempt_count, OLD.max_attempts,
           OLD.next_attempt_at, OLD.last_attempt_at, OLD.last_error, OLD.failure_code,
           OLD.failure_message, OLD.broadcast_at, OLD.completed_at)
          IS DISTINCT FROM
          (NEW.status, NEW.chain_transaction_id, NEW.tx_hash, NEW.attempt_count, NEW.max_attempts,
           NEW.next_attempt_at, NEW.last_attempt_at, NEW.last_error, NEW.failure_code,
           NEW.failure_message, NEW.broadcast_at, NEW.completed_at))
    EXECUTE FUNCTION public.notify_console_change();

CREATE OR REPLACE FUNCTION public.notify_console_change() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    -- No row data, no dynamic SQL, a bounded payload: it runs inside money writes and must not fail them.
    PERFORM pg_catalog.pg_notify('console_changes', pg_catalog.json_build_object('t', TG_TABLE_NAME)::text);
    RETURN NULL;
END;
$$;

DROP INDEX public.idx_withdrawals_payout_reference;
DROP INDEX public.idx_withdrawals_last_sweep;
DROP INDEX public.idx_withdrawals_internal_moves;

COMMIT;
