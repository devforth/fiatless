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

-- A reorged gas top-up parked once another transaction took its nonce can spend no treasury nonce again, so its plan
-- stops holding the treasury while it waits on a token leg that signed: payouts and the next plan go on.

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
          WHERE reservation.status = 'active' AND NOT EXISTS (
                SELECT 1
                  FROM public.evm_sweep_leg_executions settled
                 WHERE settled.fee_reservation_id = reservation.id
                   AND settled.leg_ordinal = leg.ordinal
                   AND settled.erc20_plan_leg_id = leg.id
                   AND (settled.status = 'settled' OR (
                        -- Version 94: a reorged gas top-up parked on the proof another transaction took its nonce.
                        settled.kind = 'gas_top_up' AND settled.status = 'operator_attention'
                        AND EXISTS (
                            SELECT 1
                              FROM public.evm_sweep_nonce_allocations allocation
                              JOIN public.evm_sweep_signed_transaction_intents intent
                                ON intent.evm_sweep_nonce_allocation_id = allocation.id
                             WHERE allocation.evm_sweep_leg_execution_id = settled.id
                               AND public.evm_nonce_consumed_elsewhere(allocation.blockchain_id, allocation.address,
                                   allocation.nonce, intent.tx_hash)))))
        UNION ALL
         SELECT allocation.blockchain_id,
            allocation.address,
            'sweep'::text AS owner_kind,
            execution.evm_sweep_item_id AS owner_id
           FROM (public.evm_sweep_nonce_allocations allocation
             JOIN public.evm_sweep_leg_executions execution ON (((execution.id = allocation.evm_sweep_leg_execution_id) AND (execution.blockchain_id = allocation.blockchain_id))))
          WHERE ((allocation.status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text, ('operator_attention'::character varying)::text]))) lane;

COMMIT;
