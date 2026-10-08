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

-- Rollback: the parked top-up frees the treasury. The lock and the evidence guard are the previous head's, unchanged.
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

CREATE OR REPLACE VIEW public.active_evm_address_lanes AS
 SELECT DISTINCT blockchain_id,
    address,
    owner_kind,
    owner_id
   FROM ( SELECT withdrawal.blockchain_id,
            (
                CASE
                    WHEN ((runtime.namespace)::text = 'eip155'::text) THEN (lower((signer.main_address)::text))::character varying
                    ELSE signer.main_address
                END)::text AS address,
            'withdrawal'::text AS owner_kind,
            withdrawal.id AS owner_id
           FROM ((public.withdrawals withdrawal
             JOIN public.chain_signer_bindings signer ON ((signer.blockchain_id = withdrawal.blockchain_id)))
             LEFT JOIN public.chain_runtime_identities runtime ON ((runtime.blockchain_id = withdrawal.blockchain_id)))
          WHERE ((withdrawal.status)::text = 'signing'::text)
        UNION ALL
         SELECT allocation.blockchain_id,
            allocation.address,
            'withdrawal'::text AS owner_kind,
            allocation.withdrawal_id AS owner_id
           FROM public.evm_nonce_allocations allocation
          WHERE ((allocation.status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text]))
        UNION ALL
         SELECT reservation.blockchain_id,
            plan.source_address,
            'sweep'::text AS owner_kind,
            reservation.evm_sweep_item_id AS owner_id
           FROM (public.evm_sweep_fee_reservations reservation
             JOIN public.evm_sweep_native_plans plan ON ((plan.id = reservation.native_plan_id)))
          WHERE ((reservation.status)::text = 'active'::text)
        UNION ALL
         SELECT reservation.blockchain_id,
            leg.from_address,
            'sweep'::text AS owner_kind,
            reservation.evm_sweep_item_id AS owner_id
           FROM (public.evm_sweep_fee_reservations reservation
             JOIN public.evm_sweep_erc20_plan_legs leg ON ((leg.erc20_plan_id = reservation.erc20_plan_id)))
          WHERE (((reservation.status)::text = 'active'::text) AND (NOT (EXISTS ( SELECT 1
                   FROM public.evm_sweep_leg_executions settled
                  WHERE ((settled.fee_reservation_id = reservation.id) AND (settled.leg_ordinal = leg.ordinal) AND (settled.erc20_plan_leg_id = leg.id) AND ((settled.status)::text = 'settled'::text))))))
        UNION ALL
         SELECT allocation.blockchain_id,
            allocation.address,
            'sweep'::text AS owner_kind,
            execution.evm_sweep_item_id AS owner_id
           FROM (public.evm_sweep_nonce_allocations allocation
             JOIN public.evm_sweep_leg_executions execution ON (((execution.id = allocation.evm_sweep_leg_execution_id) AND (execution.blockchain_id = allocation.blockchain_id))))
          WHERE ((allocation.status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text, ('operator_attention'::character varying)::text]))) lane;

COMMIT;
