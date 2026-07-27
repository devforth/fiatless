BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 35 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_leg_executions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_nonce_allocations IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_signed_transaction_intents IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_account_nonce_states IN ACCESS EXCLUSIVE MODE;

-- Refuse rather than discard, with UNSCOPED predicates. The eip155-scoped
-- guards used by migrations 18-27 become no-ops the moment a second chain
-- shares these tables; this must not copy that pattern.
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM public.evm_sweep_signed_transaction_intents
         WHERE protocol <> 'evm'
    ) THEN
        RAISE EXCEPTION 'refusing to downgrade: non-EVM signed sweep intents exist'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.evm_sweep_nonce_allocations WHERE nonce IS NULL
    ) THEN
        RAISE EXCEPTION 'refusing to downgrade: nonce-less sweep allocations exist'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.evm_sweep_nonce_allocations
         WHERE address !~ '^0x[0-9a-f]{40}$'
    ) THEN
        RAISE EXCEPTION 'refusing to downgrade: non-EVM sweep allocation addresses exist'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1
          FROM public.evm_account_nonce_states AS state
          JOIN public.blockchains AS blockchain ON blockchain.id = state.blockchain_id
          JOIN public.chains AS chain ON chain.id = blockchain.chain_id
         WHERE NOT (chain.code IN ('ethereum','bsc') OR chain.code ~ '^evm-[1-9][0-9]*$')
    ) THEN
        RAISE EXCEPTION 'refusing to downgrade: non-EVM account nonce states exist'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

ALTER TABLE public.evm_sweep_signed_transaction_intents
    DROP CONSTRAINT ck_evm_sweep_signed_intents_protocol,
    ADD CONSTRAINT ck_evm_sweep_signed_intents_protocol_evm CHECK (protocol = 'evm');

ALTER TABLE public.evm_sweep_nonce_allocations
    DROP CONSTRAINT ck_evm_sweep_nonce_allocations_nonce_by_shape,
    DROP CONSTRAINT ck_evm_sweep_nonce_allocations_address_shape,
    ADD CONSTRAINT ck_evm_sweep_nonce_allocations_address_evm CHECK (
        address ~ '^0x[0-9a-f]{40}$' AND
        address <> '0x0000000000000000000000000000000000000000'
    ),
    ALTER COLUMN nonce SET NOT NULL;

-- Migration 26's allocator, restored verbatim.
CREATE OR REPLACE FUNCTION public.allocate_evm_sweep_account_nonce()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    current_nonce NUMERIC;
    current_version BIGINT;
    execution_status TEXT;
    execution_item_id UUID;
    execution_fee_reservation_id UUID;
    execution_address TEXT;
    current_execution_fence BIGINT;
    current_execution_owner TEXT;
    current_lease_expires_at TIMESTAMPTZ;
BEGIN
    IF NEW.status <> 'allocated' THEN
        RAISE EXCEPTION 'new EVM sweep nonce allocation must start allocated'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.status, execution.evm_sweep_item_id,
           execution.fee_reservation_id, execution.source_address,
           execution.lease_fencing_token, execution.lease_owner,
           execution.lease_expires_at
      INTO execution_status, execution_item_id,
           execution_fee_reservation_id, execution_address,
           current_execution_fence, current_execution_owner,
           current_lease_expires_at
      FROM public.evm_sweep_leg_executions AS execution
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR execution_status <> 'signing' OR
       current_execution_fence IS DISTINCT FROM NEW.execution_fencing_token OR
       current_execution_owner IS DISTINCT FROM NEW.allocated_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation was attempted by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;
    IF execution_address IS DISTINCT FROM NEW.address THEN
        RAISE EXCEPTION 'EVM sweep nonce address differs from its execution source'
            USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
         WHERE reservation.id = execution_fee_reservation_id
           AND reservation.evm_sweep_item_id = execution_item_id
           AND reservation.blockchain_id = NEW.blockchain_id
           AND reservation.status = 'active'
    ) THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation requires its active fee reservation'
            USING ERRCODE = '40001';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM public.active_evm_address_lanes AS lane
         WHERE lane.blockchain_id = NEW.blockchain_id
           AND lane.address = NEW.address
           AND lane.owner_kind = 'sweep'
           AND lane.owner_id = execution_item_id
    ) THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation no longer owns its address lane'
            USING ERRCODE = '23505',
                  CONSTRAINT = 'uq_evm_outbound_address_lane';
    END IF;

    SELECT next_nonce, version
      INTO current_nonce, current_version
      FROM public.evm_account_nonce_states
     WHERE id = NEW.nonce_state_id
       AND blockchain_id = NEW.blockchain_id
       AND address = NEW.address
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state identity does not match sweep allocation'
            USING ERRCODE = '23503';
    END IF;
    IF current_nonce >= 18446744073709551615::numeric THEN
        RAISE EXCEPTION 'EVM account nonce exhausted uint64 range'
            USING ERRCODE = '22003';
    END IF;

    NEW.nonce := current_nonce;
    NEW.allocation_fencing_token := current_version + 1;
    UPDATE public.evm_account_nonce_states
       SET next_nonce = current_nonce + 1,
           version = current_version + 1,
           updated_at = clock_timestamp()
     WHERE id = NEW.nonce_state_id
       AND version = current_version;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state changed during sweep allocation'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

-- Migration 26's signed-intent insert guard, restored verbatim.
CREATE OR REPLACE FUNCTION public.validate_new_evm_sweep_signed_intent()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    current_status TEXT;
    current_fence BIGINT;
    current_owner TEXT;
    current_lease_expires_at TIMESTAMPTZ;
    allocation_status TEXT;
    allocation_fence BIGINT;
    allocation_owner TEXT;
    allocated_nonce NUMERIC;
    allocated_address TEXT;
BEGIN
    SELECT status, lease_fencing_token, lease_owner, lease_expires_at
      INTO current_status, current_fence, current_owner,
           current_lease_expires_at
      FROM public.evm_sweep_leg_executions
     WHERE id = NEW.evm_sweep_leg_execution_id
       AND evm_sweep_item_id = NEW.evm_sweep_item_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR current_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.execution_fencing_token OR
       current_owner IS DISTINCT FROM NEW.signed_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'signed EVM sweep intent was created by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT status, execution_fencing_token, allocated_by, nonce, address
      INTO allocation_status, allocation_fence, allocation_owner,
           allocated_nonce, allocated_address
      FROM public.evm_sweep_nonce_allocations
     WHERE id = NEW.evm_sweep_nonce_allocation_id
       AND evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
       AND blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR allocation_status <> 'allocated' OR
       allocation_fence IS DISTINCT FROM NEW.execution_fencing_token OR
       allocation_owner IS DISTINCT FROM NEW.signed_by THEN
        RAISE EXCEPTION 'signed EVM sweep intent requires its live immutable nonce allocation'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.protocol_identity ->> 'nonce' IS DISTINCT FROM allocated_nonce::text OR
       NEW.protocol_identity ->> 'from_address' IS DISTINCT FROM allocated_address THEN
        RAISE EXCEPTION 'signed EVM sweep protocol identity must match allocated nonce and source address'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- Migration 8's nonce-state network validator, restored verbatim.
CREATE OR REPLACE FUNCTION validate_evm_nonce_state_network()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    chain_code TEXT;
BEGIN
    SELECT chain.code
      INTO chain_code
      FROM blockchains blockchain
      JOIN chains chain ON chain.id = blockchain.chain_id
     WHERE blockchain.id = NEW.blockchain_id;
    IF NOT FOUND OR NOT (
        chain_code IN ('ethereum', 'bsc') OR
        chain_code ~ '^evm-[1-9][0-9]*$'
    ) THEN
        RAISE EXCEPTION 'EVM nonce state requires Ethereum, BSC, or evm-<positive-id> network'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- Migration 26's address-lane view, restored verbatim.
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
        UNION ALL
        SELECT allocation.blockchain_id,
               allocation.address,
               'sweep'::text AS owner_kind,
               execution.evm_sweep_item_id AS owner_id
          FROM public.evm_sweep_nonce_allocations AS allocation
          JOIN public.evm_sweep_leg_executions AS execution
            ON execution.id = allocation.evm_sweep_leg_execution_id
           AND execution.blockchain_id = allocation.blockchain_id
         WHERE allocation.status IN (
             'allocated','signed','broadcast','reconciliation_required',
             'operator_attention'
         )
  ) AS lane;

COMMIT;
