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

-- Rollback: version 177's catalog. The lock and the evidence guard are the previous head's.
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

CREATE OR REPLACE FUNCTION public.validate_withdrawal_confirmation_project_link()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    linked_hash TEXT;
    linked_state VARCHAR(16);
    linked_succeeded BOOLEAN;
    linked_namespace TEXT;
BEGIN
    IF NEW.status NOT IN ('confirming', 'confirmed') THEN
        RETURN NEW;
    END IF;

    SELECT transaction.tx_hash, transaction.state, transaction.succeeded, identity.namespace
      INTO linked_hash, linked_state, linked_succeeded, linked_namespace
      FROM chain_transactions transaction
      LEFT JOIN public.chain_runtime_identities identity
        ON identity.blockchain_id = transaction.blockchain_id
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND OR linked_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'withdrawal transaction hash differs from linked chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND linked_state <> 'confirmed' THEN
        RAISE EXCEPTION 'confirmed withdrawal requires a confirmed chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND linked_namespace = 'eip155' AND
       linked_succeeded IS DISTINCT FROM TRUE THEN
        RAISE EXCEPTION 'confirmed EVM withdrawal requires a successful receipt outcome'
            USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM project_chain_transaction_roles visibility
         WHERE visibility.chain_transaction_id = NEW.chain_transaction_id
           AND visibility.blockchain_id = NEW.blockchain_id
           AND visibility.role = 'withdrawal'
    ) THEN
        RAISE EXCEPTION 'withdrawal transaction has no visibility row with the withdrawal role'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

COMMIT;
