BEGIN;
SET LOCAL search_path = pg_catalog, public;

-- Migration 26 down removes the durable pre-send EVM sweep preparation tuple
-- and restores the exact post-migration-25 schema: the four-branch address-lane
-- projection, migration 12's untouched withdrawal nonce allocator, and the pre-26
-- privilege boundary. Signed intents, attempts, nonce ownership, and
-- reconciliation cases are append-only money evidence, so the downgrade refuses
-- while any of it exists rather than erasing it.

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 26 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Session/item/withdrawal barriers stop both workflow families first, then the
-- shared plan/reservation/nonce relations, then the migration-26 evidence
-- tables, matching the runtime lock order so downgrade never inverts a lock a
-- live writer holds.
LOCK TABLE public.evm_sweep_sessions, public.evm_sweep_items, public.withdrawals,
           public.evm_nonce_allocations
    IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_native_plans, public.evm_sweep_erc20_plans,
           public.evm_sweep_erc20_plan_legs, public.evm_sweep_fee_reservations,
           public.evm_account_nonce_states
    IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_leg_executions, public.evm_sweep_nonce_allocations,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_broadcast_attempts,
           public.evm_sweep_reconciliation_cases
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
        RAISE EXCEPTION 'cannot downgrade migration 26 while EVM sweep capability is enabled'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_leg_executions) THEN
        RAISE EXCEPTION 'cannot downgrade migration 26 while EVM sweep leg execution evidence exists'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

-- Restore migration 25's four-branch active address-lane projection. CREATE OR
-- REPLACE keeps the migration-25 SELECT grants to fiatless_runtime and
-- fiatless_sweep_writer and drops the sweep nonce-allocation union branch.
CREATE OR REPLACE VIEW public.active_evm_address_lanes AS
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

DROP VIEW public.active_evm_nonce_lanes;

-- These guards are attached to migration-25 relations, so remove them before
-- dropping the migration-26 routines. The nonce guard is the only change made
-- to migration 12's allocator family; the allocator body and ACL stay untouched.
DROP TRIGGER evm_nonce_allocations_cross_family_guard
    ON public.evm_nonce_allocations;
DROP TRIGGER evm_sweep_sessions_execution_consistency
    ON public.evm_sweep_sessions;
DROP TRIGGER evm_sweep_items_execution_consistency
    ON public.evm_sweep_items;
DROP TRIGGER evm_sweep_fee_reservations_execution_consistency
    ON public.evm_sweep_fee_reservations;

-- Drop the append-only evidence relations together so their mutual broadcast
-- attempt / reconciliation case foreign keys resolve in one statement. This also
-- removes their triggers, indexes, and privilege grants.
DROP TABLE public.evm_sweep_reconciliation_cases,
           public.evm_sweep_broadcast_attempts,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_leg_executions;

DROP FUNCTION public.protect_evm_sweep_reconciliation_case();
DROP FUNCTION public.validate_new_evm_sweep_reconciliation_case();
DROP FUNCTION public.validate_new_evm_sweep_broadcast_attempt();
DROP FUNCTION public.protect_evm_sweep_broadcast_attempt();
DROP FUNCTION public.protect_evm_sweep_leg_execution();
DROP FUNCTION public.check_evm_sweep_execution_parent_consistency();
DROP FUNCTION public.assert_evm_sweep_execution_parent_consistency(UUID);
DROP FUNCTION public.validate_new_evm_sweep_leg_execution();
DROP FUNCTION public.reject_evm_sweep_signed_intent_mutation();
DROP FUNCTION public.validate_new_evm_sweep_signed_intent();
DROP FUNCTION public.protect_evm_sweep_nonce_allocation();
DROP FUNCTION public.allocate_evm_sweep_account_nonce();
DROP FUNCTION public.guard_evm_outbound_nonce_family();

-- Remove the composite execution-identity constraints migration 26 added to the
-- reused plan/reservation/item relations. They can drop only after the leg
-- execution foreign keys that referenced them are gone above.
ALTER TABLE public.evm_sweep_erc20_plan_legs
    DROP CONSTRAINT uq_evm_sweep_erc20_execution_leg;
ALTER TABLE public.evm_sweep_erc20_plans
    DROP CONSTRAINT uq_evm_sweep_erc20_execution_plan;
ALTER TABLE public.evm_sweep_native_plans
    DROP CONSTRAINT uq_evm_sweep_native_execution_plan;
ALTER TABLE public.evm_sweep_fee_reservations
    DROP CONSTRAINT uq_evm_sweep_fee_res_execution_identity;
ALTER TABLE public.evm_sweep_items
    DROP CONSTRAINT uq_evm_sweep_items_execution_identity;

-- Migration 26 was the only grantor of sweep-writer access to the shared nonce
-- state table. The post-25 boundary has none; all migration-26 table grants
-- disappear with the tables above.
REVOKE ALL PRIVILEGES ON TABLE public.evm_account_nonce_states
    FROM fiatless_sweep_writer;

COMMIT;
