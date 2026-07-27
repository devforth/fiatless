BEGIN;
SET LOCAL search_path = pg_catalog, public;

-- Migration 26 stores the durable, pre-send EVM sweep preparation tuple.
-- Policy selection, current-plan admission, signing, and workflow decisions
-- remain in the fenced Go transaction. The schema owns durable identity,
-- immutable signed evidence, lifecycle shape, and cross-replica nonce lanes.
--
-- This release does not record a provider acceptance, consume a fee hold,
-- create an accounting posting, or expose a send command.

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 26 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

LOCK TABLE public.evm_sweep_sessions, public.evm_sweep_items,
           public.withdrawals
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
        RAISE EXCEPTION 'cannot apply migration 26 while EVM sweep capability is enabled'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

-- Composite identities make a lazily materialized execution prove that its
-- item, selected immutable plan, and still-active fee reservation all belong
-- to the same project/network tuple. The plan-leg ordinal is part of the
-- execution key even though the v1 Go owner materializes only native and
-- one-leg ERC-20 transfers.
ALTER TABLE public.evm_sweep_items
    ADD CONSTRAINT uq_evm_sweep_items_execution_identity
        UNIQUE (id, session_id, project_id, blockchain_id, chain_asset_id);

ALTER TABLE public.evm_sweep_fee_reservations
    ADD CONSTRAINT uq_evm_sweep_fee_res_execution_identity
        UNIQUE (id, evm_sweep_item_id, project_id, blockchain_id);

ALTER TABLE public.evm_sweep_native_plans
    ADD CONSTRAINT uq_evm_sweep_native_execution_plan
        UNIQUE (
            id, evm_sweep_item_id, blockchain_id, chain_asset_id,
            plan_generation, source_address, destination_address
        );

ALTER TABLE public.evm_sweep_erc20_plans
    ADD CONSTRAINT uq_evm_sweep_erc20_execution_plan
        UNIQUE (
            id, evm_sweep_item_id, blockchain_id, token_chain_asset_id,
            plan_generation, source_address, treasury_address
        );

ALTER TABLE public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT uq_evm_sweep_erc20_execution_leg
        UNIQUE (
            id, erc20_plan_id, blockchain_id, ordinal, kind, from_address
        );

CREATE TABLE public.evm_sweep_leg_executions (
    id UUID PRIMARY KEY,
    evm_sweep_item_id UUID NOT NULL,
    session_id UUID NOT NULL,
    project_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    chain_asset_id UUID NOT NULL,
    fee_reservation_id UUID NOT NULL,
    native_plan_id UUID,
    erc20_plan_id UUID,
    erc20_plan_leg_id UUID,
    plan_generation BIGINT NOT NULL CHECK (plan_generation > 0),
    leg_ordinal SMALLINT NOT NULL CHECK (leg_ordinal >= 0),
    kind VARCHAR(32) NOT NULL
        CHECK (kind IN ('native_transfer','token_transfer')),
    source_address TEXT NOT NULL CHECK (
        source_address ~ '^0x[0-9a-f]{40}$' AND
        source_address <> '0x0000000000000000000000000000000000000000'
    ),
    destination_address TEXT NOT NULL CHECK (
        destination_address ~ '^0x[0-9a-f]{40}$' AND
        destination_address <> '0x0000000000000000000000000000000000000000' AND
        destination_address <> source_address
    ),
    status VARCHAR(32) NOT NULL DEFAULT 'queued' CHECK (status IN (
        'queued','signing','broadcast','reconciliation_required',
        'failed','operator_attention','cancelled'
    )),
    lease_owner VARCHAR(255),
    lease_acquired_at TIMESTAMPTZ(6),
    lease_expires_at TIMESTAMPTZ(6),
    lease_fencing_token BIGINT NOT NULL DEFAULT 0
        CHECK (lease_fencing_token >= 0),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts INTEGER NOT NULL DEFAULT 20 CHECK (max_attempts > 0),
    last_attempt_at TIMESTAMPTZ(6),
    failure_code VARCHAR(100),
    attention_reason_code VARCHAR(100),
    attention_requested_at TIMESTAMPTZ(6),
    cancelled_by VARCHAR(255),
    cancel_reason_code VARCHAR(100),
    cancelled_at TIMESTAMPTZ(6),
    created_by VARCHAR(255) NOT NULL CHECK (btrim(created_by) <> ''),
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(metadata) = 'object'),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_evm_sweep_leg_executions_plan_leg
        UNIQUE (evm_sweep_item_id, plan_generation, leg_ordinal),
    CONSTRAINT uq_evm_sweep_leg_executions_fee_leg
        UNIQUE (fee_reservation_id, leg_ordinal),
    CONSTRAINT uq_evm_sweep_leg_executions_network_identity
        UNIQUE (id, blockchain_id),
    CONSTRAINT uq_evm_sweep_leg_executions_project_identity
        UNIQUE (id, project_id, blockchain_id),
    CONSTRAINT uq_evm_sweep_leg_executions_item_identity
        UNIQUE (id, evm_sweep_item_id, blockchain_id),
    CONSTRAINT fk_evm_sweep_leg_executions_item
        FOREIGN KEY (
            evm_sweep_item_id, session_id, project_id,
            blockchain_id, chain_asset_id
        )
        REFERENCES public.evm_sweep_items(
            id, session_id, project_id, blockchain_id, chain_asset_id
        )
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_leg_executions_fee
        FOREIGN KEY (
            fee_reservation_id, evm_sweep_item_id, project_id, blockchain_id
        )
        REFERENCES public.evm_sweep_fee_reservations(
            id, evm_sweep_item_id, project_id, blockchain_id
        )
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_leg_executions_native_plan
        FOREIGN KEY (
            native_plan_id, evm_sweep_item_id, blockchain_id, chain_asset_id,
            plan_generation, source_address, destination_address
        )
        REFERENCES public.evm_sweep_native_plans(
            id, evm_sweep_item_id, blockchain_id, chain_asset_id,
            plan_generation, source_address, destination_address
        )
        MATCH SIMPLE ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_leg_executions_erc20_plan
        FOREIGN KEY (
            erc20_plan_id, evm_sweep_item_id, blockchain_id, chain_asset_id,
            plan_generation, source_address, destination_address
        )
        REFERENCES public.evm_sweep_erc20_plans(
            id, evm_sweep_item_id, blockchain_id, token_chain_asset_id,
            plan_generation, source_address, treasury_address
        )
        MATCH SIMPLE ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_leg_executions_erc20_leg
        FOREIGN KEY (
            erc20_plan_leg_id, erc20_plan_id, blockchain_id,
            leg_ordinal, kind, source_address
        )
        REFERENCES public.evm_sweep_erc20_plan_legs(
            id, erc20_plan_id, blockchain_id, ordinal, kind, from_address
        )
        MATCH SIMPLE ON DELETE RESTRICT,
    CONSTRAINT ck_evm_sweep_leg_executions_plan_shape CHECK (
        (
            kind = 'native_transfer' AND
            native_plan_id IS NOT NULL AND
            erc20_plan_id IS NULL AND erc20_plan_leg_id IS NULL
        ) OR (
            kind = 'token_transfer' AND
            native_plan_id IS NULL AND
            erc20_plan_id IS NOT NULL AND erc20_plan_leg_id IS NOT NULL
        )
    ),
    CONSTRAINT ck_evm_sweep_leg_executions_lease CHECK (
        (
            status = 'signing' AND
            lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND
            lease_acquired_at IS NOT NULL AND lease_expires_at IS NOT NULL AND
            lease_expires_at > lease_acquired_at AND
            lease_fencing_token > 0 AND attempt_count > 0 AND
            last_attempt_at IS NOT NULL
        ) OR (
            status <> 'signing' AND
            lease_owner IS NULL AND lease_acquired_at IS NULL AND
            lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_evm_sweep_leg_executions_attempts
        CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_evm_sweep_leg_executions_terminal_shape CHECK (
        (
            status = 'failed' AND failure_code IS NOT NULL AND
            btrim(failure_code) <> '' AND
            attention_reason_code IS NULL AND attention_requested_at IS NULL AND
            cancelled_by IS NULL AND cancel_reason_code IS NULL AND
            cancelled_at IS NULL
        ) OR (
            status = 'operator_attention' AND failure_code IS NULL AND
            attention_reason_code IS NOT NULL AND
            btrim(attention_reason_code) <> '' AND
            attention_requested_at IS NOT NULL AND
            cancelled_by IS NULL AND cancel_reason_code IS NULL AND
            cancelled_at IS NULL
        ) OR (
            status = 'cancelled' AND failure_code IS NULL AND
            attention_reason_code IS NULL AND attention_requested_at IS NULL AND
            cancelled_by IS NOT NULL AND btrim(cancelled_by) <> '' AND
            cancel_reason_code IS NOT NULL AND btrim(cancel_reason_code) <> '' AND
            cancelled_at IS NOT NULL
        ) OR (
            status NOT IN ('failed','operator_attention','cancelled') AND
            failure_code IS NULL AND
            attention_reason_code IS NULL AND attention_requested_at IS NULL AND
            cancelled_by IS NULL AND cancel_reason_code IS NULL AND
            cancelled_at IS NULL
        )
    ),
    CHECK (last_attempt_at IS NULL OR last_attempt_at >= created_at),
    CHECK (attention_requested_at IS NULL OR attention_requested_at >= created_at),
    CHECK (cancelled_at IS NULL OR cancelled_at >= created_at),
    CHECK (updated_at >= created_at)
);

CREATE FUNCTION public.validate_new_evm_sweep_leg_execution()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    current_session_status TEXT;
    current_item_status TEXT;
    current_reservation_status TEXT;
    current_plan_generation BIGINT;
    current_native_plan_id UUID;
    current_erc20_plan_id UUID;
BEGIN
    IF NEW.status <> 'queued' OR NEW.max_attempts <> 20 OR
       NEW.lease_owner IS NOT NULL OR NEW.lease_acquired_at IS NOT NULL OR
       NEW.lease_expires_at IS NOT NULL OR NEW.lease_fencing_token <> 0 OR
       NEW.attempt_count <> 0 OR NEW.last_attempt_at IS NOT NULL OR
       NEW.failure_code IS NOT NULL OR NEW.attention_reason_code IS NOT NULL OR
       NEW.attention_requested_at IS NOT NULL OR NEW.cancelled_by IS NOT NULL OR
       NEW.cancel_reason_code IS NOT NULL OR NEW.cancelled_at IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep leg execution must start queued and unowned'
            USING ERRCODE = '23514';
    END IF;

    SELECT session.status, item.status, reservation.status,
           reservation.plan_generation,
           reservation.native_plan_id, reservation.erc20_plan_id
      INTO current_session_status, current_item_status,
           current_reservation_status, current_plan_generation,
           current_native_plan_id, current_erc20_plan_id
      FROM public.evm_sweep_sessions AS session
      JOIN public.evm_sweep_items AS item
        ON item.id = NEW.evm_sweep_item_id
       AND item.session_id = session.id
       AND item.project_id = session.project_id
       AND item.blockchain_id = session.blockchain_id
       AND item.chain_asset_id = session.chain_asset_id
      JOIN public.evm_sweep_fee_reservations AS reservation
        ON reservation.id = NEW.fee_reservation_id
       AND reservation.evm_sweep_item_id = item.id
       AND reservation.project_id = item.project_id
       AND reservation.blockchain_id = item.blockchain_id
     WHERE session.id = NEW.session_id
       AND session.project_id = NEW.project_id
       AND session.blockchain_id = NEW.blockchain_id
       AND session.chain_asset_id = NEW.chain_asset_id
     FOR SHARE OF session, item, reservation;
    IF NOT FOUND OR current_session_status <> 'planned' OR
       current_item_status <> 'reserved' OR
       current_reservation_status <> 'active' OR
       current_plan_generation IS DISTINCT FROM NEW.plan_generation OR NOT (
           (
               NEW.kind = 'native_transfer' AND
               current_native_plan_id IS NOT DISTINCT FROM NEW.native_plan_id AND
               current_erc20_plan_id IS NULL
           ) OR (
               NEW.kind = 'token_transfer' AND
               current_native_plan_id IS NULL AND
               current_erc20_plan_id IS NOT DISTINCT FROM NEW.erc20_plan_id
           )
       ) THEN
        RAISE EXCEPTION 'EVM sweep leg execution must match its active exact reserved plan'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_leg_executions_insert_guard
BEFORE INSERT ON public.evm_sweep_leg_executions
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_evm_sweep_leg_execution();

COMMENT ON COLUMN public.evm_sweep_leg_executions.destination_address IS
    'Logical beneficiary: the native recipient or ERC-20 treasury. The ERC-20 plan leg retains the transaction-envelope token contract.';

CREATE INDEX idx_evm_sweep_leg_executions_claim
    ON public.evm_sweep_leg_executions(
        blockchain_id, status, lease_expires_at, created_at, id
    )
    WHERE status IN ('queued','signing');

CREATE TABLE public.evm_sweep_nonce_allocations (
    id UUID PRIMARY KEY,
    nonce_state_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    address TEXT NOT NULL CHECK (
        address ~ '^0x[0-9a-f]{40}$' AND
        address <> '0x0000000000000000000000000000000000000000'
    ),
    evm_sweep_leg_execution_id UUID NOT NULL,
    execution_fencing_token BIGINT NOT NULL
        CHECK (execution_fencing_token > 0),
    generation BIGINT NOT NULL DEFAULT 1 CHECK (generation > 0),
    nonce NUMERIC NOT NULL,
    allocation_fencing_token BIGINT NOT NULL
        CHECK (allocation_fencing_token > 0),
    allocated_by VARCHAR(255) NOT NULL CHECK (btrim(allocated_by) <> ''),
    status VARCHAR(32) NOT NULL DEFAULT 'allocated' CHECK (status IN (
        'allocated','signed','broadcast','reconciliation_required',
        'confirmed','replaced','operator_attention'
    )),
    signed_at TIMESTAMPTZ(6),
    broadcast_at TIMESTAMPTZ(6),
    terminal_at TIMESTAMPTZ(6),
    metadata JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(metadata) = 'object'),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_evm_sweep_nonce_allocations_nonce
        UNIQUE (nonce_state_id, nonce),
    CONSTRAINT uq_evm_sweep_nonce_allocations_execution_generation
        UNIQUE (evm_sweep_leg_execution_id, generation),
    CONSTRAINT uq_evm_sweep_nonce_allocations_fence
        UNIQUE (nonce_state_id, allocation_fencing_token),
    CONSTRAINT uq_evm_sweep_nonce_allocations_identity
        UNIQUE (
            id, evm_sweep_leg_execution_id, blockchain_id
        ),
    CONSTRAINT uq_evm_sweep_nonce_allocations_generation_identity
        UNIQUE (
            id, evm_sweep_leg_execution_id, blockchain_id, generation
        ),
    CONSTRAINT fk_evm_sweep_nonce_allocations_state
        FOREIGN KEY (nonce_state_id, blockchain_id, address)
        REFERENCES public.evm_account_nonce_states(
            id, blockchain_id, address
        )
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_nonce_allocations_execution
        FOREIGN KEY (evm_sweep_leg_execution_id, blockchain_id)
        REFERENCES public.evm_sweep_leg_executions(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT ck_evm_sweep_nonce_allocations_nonce CHECK (
        nonce >= 0 AND trunc(nonce) = nonce AND
        nonce <= 18446744073709551615::numeric
    ),
    CONSTRAINT ck_evm_sweep_nonce_allocations_lifecycle CHECK (
        (
            status = 'allocated' AND signed_at IS NULL AND
            broadcast_at IS NULL AND terminal_at IS NULL
        ) OR (
            status = 'signed' AND signed_at IS NOT NULL AND
            broadcast_at IS NULL AND terminal_at IS NULL
        ) OR (
            status = 'broadcast' AND signed_at IS NOT NULL AND
            broadcast_at IS NOT NULL AND terminal_at IS NULL
        ) OR (
            status = 'reconciliation_required' AND signed_at IS NOT NULL AND
            terminal_at IS NULL
        ) OR (
            status IN ('confirmed','replaced') AND signed_at IS NOT NULL AND
            broadcast_at IS NOT NULL AND terminal_at IS NOT NULL
        ) OR (
            status = 'operator_attention' AND signed_at IS NOT NULL AND
            terminal_at IS NOT NULL
        )
    ),
    CHECK (signed_at IS NULL OR signed_at >= created_at),
    CHECK (broadcast_at IS NULL OR broadcast_at >= signed_at),
    CHECK (terminal_at IS NULL OR terminal_at >= COALESCE(broadcast_at, signed_at)),
    CHECK (updated_at >= created_at)
);

CREATE UNIQUE INDEX uq_evm_sweep_nonce_allocations_one_nonterminal
    ON public.evm_sweep_nonce_allocations(nonce_state_id)
    WHERE status IN (
        'allocated','signed','broadcast','reconciliation_required',
        'operator_attention'
    );

CREATE INDEX idx_evm_sweep_nonce_allocations_reconciliation
    ON public.evm_sweep_nonce_allocations(updated_at, id)
    WHERE status IN ('reconciliation_required','operator_attention');

-- Each existing family allocator already locks and advances the same nonce-state
-- row. This small trigger adds only the cross-family predicate: it takes that
-- same row lock itself, so trigger-name ordering cannot weaken serialization.
-- SECURITY DEFINER avoids granting either production identity direct visibility
-- into the other family's allocation evidence.
CREATE FUNCTION public.guard_evm_outbound_nonce_family()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
AS $$
DECLARE
    locked_nonce_state_id UUID;
BEGIN
    SELECT state.id
      INTO locked_nonce_state_id
      FROM public.evm_account_nonce_states AS state
     WHERE state.id = NEW.nonce_state_id
       AND state.blockchain_id = NEW.blockchain_id
       AND state.address = NEW.address
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state identity does not match outbound allocation'
            USING ERRCODE = '23503';
    END IF;

    IF TG_TABLE_NAME = 'evm_nonce_allocations' THEN
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_nonce_allocations AS allocation
             WHERE allocation.nonce_state_id = NEW.nonce_state_id
               AND allocation.status IN (
                   'allocated','signed','broadcast','reconciliation_required',
                   'operator_attention'
               )
        ) THEN
            RAISE EXCEPTION 'EVM nonce state already has a nonterminal sweep allocation'
                USING ERRCODE = '23505',
                      CONSTRAINT = 'uq_evm_outbound_nonce_lane_one_nonterminal';
        END IF;
    ELSIF TG_TABLE_NAME = 'evm_sweep_nonce_allocations' THEN
        IF EXISTS (
            SELECT 1
              FROM public.evm_nonce_allocations AS allocation
             WHERE allocation.nonce_state_id = NEW.nonce_state_id
               AND allocation.status IN (
                   'allocated','signed','broadcast','reconciliation_required'
               )
        ) THEN
            RAISE EXCEPTION 'EVM nonce state already has a nonterminal withdrawal allocation'
                USING ERRCODE = '23505',
                      CONSTRAINT = 'uq_evm_outbound_nonce_lane_one_nonterminal';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported EVM outbound nonce allocation family'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_nonce_allocations_cross_family_guard
BEFORE INSERT ON public.evm_nonce_allocations
FOR EACH ROW
EXECUTE FUNCTION public.guard_evm_outbound_nonce_family();

CREATE FUNCTION public.allocate_evm_sweep_account_nonce()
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

CREATE TRIGGER evm_sweep_nonce_allocations_allocator
BEFORE INSERT ON public.evm_sweep_nonce_allocations
FOR EACH ROW
EXECUTE FUNCTION public.allocate_evm_sweep_account_nonce();

CREATE TRIGGER evm_sweep_nonce_allocations_cross_family_guard
BEFORE INSERT ON public.evm_sweep_nonce_allocations
FOR EACH ROW
EXECUTE FUNCTION public.guard_evm_outbound_nonce_family();

CREATE FUNCTION public.protect_evm_sweep_nonce_allocation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep nonce allocations cannot be deleted or reused'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.nonce_state_id IS DISTINCT FROM OLD.nonce_state_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.execution_fencing_token IS DISTINCT FROM OLD.execution_fencing_token OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.nonce IS DISTINCT FROM OLD.nonce OR
       NEW.allocation_fencing_token IS DISTINCT FROM OLD.allocation_fencing_token OR
       NEW.allocated_by IS DISTINCT FROM OLD.allocated_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation identity and fences are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN ('confirmed','replaced','operator_attention') AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep nonce allocations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.signed_at IS NOT NULL AND NEW.signed_at IS DISTINCT FROM OLD.signed_at THEN
        RAISE EXCEPTION 'EVM sweep allocation signed timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.broadcast_at IS NOT NULL AND
       NEW.broadcast_at IS DISTINCT FROM OLD.broadcast_at THEN
        RAISE EXCEPTION 'EVM sweep allocation broadcast timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.terminal_at IS NOT NULL AND
       NEW.terminal_at IS DISTINCT FROM OLD.terminal_at THEN
        RAISE EXCEPTION 'EVM sweep allocation terminal timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'allocated' AND
         NEW.status IN ('signed','reconciliation_required','operator_attention')) OR
        (OLD.status = 'signed' AND
         NEW.status IN ('broadcast','reconciliation_required','operator_attention')) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN (
             'confirmed','replaced','reconciliation_required','operator_attention'
         )) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN (
             'signed','broadcast','confirmed','replaced','operator_attention'
         ))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep nonce allocation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_nonce_allocations_identity_guard
BEFORE UPDATE OR DELETE ON public.evm_sweep_nonce_allocations
FOR EACH ROW
EXECUTE FUNCTION public.protect_evm_sweep_nonce_allocation();

CREATE TABLE public.evm_sweep_signed_transaction_intents (
    id UUID PRIMARY KEY,
    evm_sweep_leg_execution_id UUID NOT NULL,
    evm_sweep_nonce_allocation_id UUID NOT NULL,
    evm_sweep_item_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    signing_generation BIGINT NOT NULL CHECK (signing_generation > 0),
    execution_fencing_token BIGINT NOT NULL
        CHECK (execution_fencing_token > 0),
    protocol VARCHAR(16) NOT NULL CHECK (protocol = 'evm'),
    protocol_identity JSONB NOT NULL
        CHECK (jsonb_typeof(protocol_identity) = 'object'),
    tx_hash TEXT NOT NULL CHECK (tx_hash ~ '^0x[0-9a-f]{64}$'),
    signed_transaction_bytes BYTEA NOT NULL CHECK (
        octet_length(signed_transaction_bytes) BETWEEN 1 AND 1048576
    ),
    signed_transaction_sha256 BYTEA NOT NULL CHECK (
        octet_length(signed_transaction_sha256) = 32
    ),
    serializer VARCHAR(64) NOT NULL CHECK (btrim(serializer) <> ''),
    signer_key_reference VARCHAR(512) NOT NULL
        CHECK (btrim(signer_key_reference) <> ''),
    signer_key_version VARCHAR(255) NOT NULL
        CHECK (btrim(signer_key_version) <> ''),
    signed_by VARCHAR(255) NOT NULL CHECK (btrim(signed_by) <> ''),
    signed_at TIMESTAMPTZ(6) NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_evm_sweep_signed_intents_execution_generation
        UNIQUE (evm_sweep_leg_execution_id, signing_generation),
    CONSTRAINT uq_evm_sweep_signed_intents_allocation
        UNIQUE (evm_sweep_nonce_allocation_id),
    CONSTRAINT uq_evm_sweep_signed_intents_network_hash
        UNIQUE (blockchain_id, tx_hash),
    CONSTRAINT uq_evm_sweep_signed_intents_network_bytes
        UNIQUE (blockchain_id, signed_transaction_sha256),
    CONSTRAINT uq_evm_sweep_signed_intents_identity
        UNIQUE (id, evm_sweep_leg_execution_id, blockchain_id),
    CONSTRAINT fk_evm_sweep_signed_intents_execution
        FOREIGN KEY (
            evm_sweep_leg_execution_id, evm_sweep_item_id, blockchain_id
        )
        REFERENCES public.evm_sweep_leg_executions(
            id, evm_sweep_item_id, blockchain_id
        )
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_signed_intents_allocation
        FOREIGN KEY (
            evm_sweep_nonce_allocation_id,
            evm_sweep_leg_execution_id,
            blockchain_id,
            signing_generation
        )
        REFERENCES public.evm_sweep_nonce_allocations(
            id, evm_sweep_leg_execution_id, blockchain_id, generation
        )
        ON DELETE RESTRICT,
    CHECK (signed_at >= created_at - INTERVAL '10 minutes')
);

COMMENT ON TABLE public.evm_sweep_signed_transaction_intents IS
    'Immutable EVM sweep bytes. Network hash and byte-digest uniqueness is enforced within the sweep family; cross-family withdrawal/sweep collision arbitration remains an explicit pre-mainnet ADR and migration gate.';

CREATE FUNCTION public.validate_new_evm_sweep_signed_intent()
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

CREATE TRIGGER evm_sweep_signed_intents_insert_guard
BEFORE INSERT ON public.evm_sweep_signed_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_evm_sweep_signed_intent();

CREATE FUNCTION public.reject_evm_sweep_signed_intent_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    RAISE EXCEPTION 'signed EVM sweep transaction identity and bytes are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER evm_sweep_signed_intents_immutable
BEFORE UPDATE OR DELETE ON public.evm_sweep_signed_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.reject_evm_sweep_signed_intent_mutation();

CREATE TABLE public.evm_sweep_broadcast_attempts (
    id UUID PRIMARY KEY,
    signed_transaction_intent_id UUID NOT NULL,
    evm_sweep_leg_execution_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    attempt_number INTEGER NOT NULL CHECK (attempt_number > 0),
    attempt_token UUID NOT NULL UNIQUE,
    execution_fencing_token BIGINT NOT NULL
        CHECK (execution_fencing_token > 0),
    reconciliation_case_id UUID,
    reconciliation_fencing_token BIGINT,
    provider VARCHAR(100) NOT NULL CHECK (btrim(provider) <> ''),
    worker_id VARCHAR(255) NOT NULL CHECK (btrim(worker_id) <> ''),
    status VARCHAR(16) NOT NULL DEFAULT 'started'
        CHECK (status = 'started'),
    safe_context JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(safe_context) = 'object'),
    started_at TIMESTAMPTZ(6) NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_evm_sweep_broadcast_attempt_number
        UNIQUE (signed_transaction_intent_id, attempt_number),
    CONSTRAINT uq_evm_sweep_broadcast_attempts_identity
        UNIQUE (
            id, signed_transaction_intent_id,
            evm_sweep_leg_execution_id, blockchain_id
        ),
    CONSTRAINT fk_evm_sweep_broadcast_attempts_intent
        FOREIGN KEY (
            signed_transaction_intent_id,
            evm_sweep_leg_execution_id,
            blockchain_id
        )
        REFERENCES public.evm_sweep_signed_transaction_intents(
            id, evm_sweep_leg_execution_id, blockchain_id
        )
        ON DELETE RESTRICT,
    CONSTRAINT ck_evm_sweep_broadcast_attempts_reconciliation CHECK (
        (
            reconciliation_case_id IS NULL AND
            reconciliation_fencing_token IS NULL
        ) OR (
            reconciliation_case_id IS NOT NULL AND
            reconciliation_fencing_token IS NOT NULL AND
            reconciliation_fencing_token > 0
        )
    ),
    CHECK (started_at >= created_at - INTERVAL '10 minutes')
);

CREATE UNIQUE INDEX uq_evm_sweep_broadcast_attempts_initial
    ON public.evm_sweep_broadcast_attempts(signed_transaction_intent_id)
    WHERE reconciliation_case_id IS NULL;

CREATE INDEX idx_evm_sweep_broadcast_attempts_started
    ON public.evm_sweep_broadcast_attempts(started_at, id);

CREATE TABLE public.evm_sweep_reconciliation_cases (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL
        REFERENCES public.projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL,
    evm_sweep_leg_execution_id UUID NOT NULL,
    signed_transaction_intent_id UUID NOT NULL,
    broadcast_attempt_id UUID NOT NULL,
    generation BIGINT NOT NULL DEFAULT 1 CHECK (generation > 0),
    reason_code VARCHAR(100) NOT NULL CHECK (btrim(reason_code) <> ''),
    status VARCHAR(32) NOT NULL DEFAULT 'pending' CHECK (status IN (
        'pending','running','retry','operator_attention'
    )),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts INTEGER NOT NULL DEFAULT 20 CHECK (max_attempts > 0),
    next_attempt_at TIMESTAMPTZ(6) DEFAULT CURRENT_TIMESTAMP,
    last_attempt_at TIMESTAMPTZ(6),
    lease_owner VARCHAR(255),
    lease_acquired_at TIMESTAMPTZ(6),
    lease_expires_at TIMESTAMPTZ(6),
    lease_fencing_token BIGINT NOT NULL DEFAULT 0
        CHECK (lease_fencing_token >= 0),
    last_safe_error_code VARCHAR(100),
    last_error_at TIMESTAMPTZ(6),
    safe_context JSONB NOT NULL DEFAULT '{}'::jsonb
        CHECK (jsonb_typeof(safe_context) = 'object'),
    attention_reason_code VARCHAR(100),
    attention_requested_at TIMESTAMPTZ(6),
    created_by VARCHAR(255) NOT NULL CHECK (btrim(created_by) <> ''),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_evm_sweep_reconciliation_intent
        UNIQUE (signed_transaction_intent_id),
    CONSTRAINT uq_evm_sweep_reconciliation_identity
        UNIQUE (
            id, signed_transaction_intent_id,
            evm_sweep_leg_execution_id, blockchain_id
        ),
    CONSTRAINT fk_evm_sweep_reconciliation_execution
        FOREIGN KEY (
            evm_sweep_leg_execution_id, project_id, blockchain_id
        )
        REFERENCES public.evm_sweep_leg_executions(
            id, project_id, blockchain_id
        )
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_reconciliation_intent
        FOREIGN KEY (
            signed_transaction_intent_id,
            evm_sweep_leg_execution_id,
            blockchain_id
        )
        REFERENCES public.evm_sweep_signed_transaction_intents(
            id, evm_sweep_leg_execution_id, blockchain_id
        )
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_reconciliation_attempt
        FOREIGN KEY (
            broadcast_attempt_id, signed_transaction_intent_id,
            evm_sweep_leg_execution_id, blockchain_id
        )
        REFERENCES public.evm_sweep_broadcast_attempts(
            id, signed_transaction_intent_id,
            evm_sweep_leg_execution_id, blockchain_id
        )
        ON DELETE RESTRICT,
    CONSTRAINT ck_evm_sweep_reconciliation_attempts
        CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_evm_sweep_reconciliation_lease CHECK (
        (
            status = 'running' AND
            lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND
            lease_acquired_at IS NOT NULL AND lease_expires_at IS NOT NULL AND
            lease_expires_at > lease_acquired_at AND
            lease_fencing_token > 0 AND attempt_count > 0 AND
            last_attempt_at IS NOT NULL
        ) OR (
            status <> 'running' AND
            lease_owner IS NULL AND lease_acquired_at IS NULL AND
            lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_evm_sweep_reconciliation_attention CHECK (
        (
            status = 'operator_attention' AND
            attention_reason_code IS NOT NULL AND
            btrim(attention_reason_code) <> '' AND
            attention_requested_at IS NOT NULL AND next_attempt_at IS NULL
        ) OR (
            status <> 'operator_attention' AND
            attention_reason_code IS NULL AND attention_requested_at IS NULL
        )
    ),
    CHECK (last_attempt_at IS NULL OR last_attempt_at >= created_at),
    CHECK (last_error_at IS NULL OR last_error_at >= created_at),
    CHECK (attention_requested_at IS NULL OR attention_requested_at >= created_at),
    CHECK (updated_at >= created_at)
);

ALTER TABLE public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT fk_evm_sweep_broadcast_attempts_reconciliation
        FOREIGN KEY (
            reconciliation_case_id, signed_transaction_intent_id,
            evm_sweep_leg_execution_id, blockchain_id
        )
        REFERENCES public.evm_sweep_reconciliation_cases(
            id, signed_transaction_intent_id,
            evm_sweep_leg_execution_id, blockchain_id
        )
        MATCH SIMPLE ON DELETE RESTRICT;

CREATE FUNCTION public.assert_evm_sweep_execution_parent_consistency(
    checked_session_id UUID
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF checked_session_id IS NULL THEN
        RAISE EXCEPTION 'EVM sweep execution consistency requires a session'
            USING ERRCODE = '23503';
    END IF;
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_leg_executions AS execution
          JOIN public.evm_sweep_items AS item
            ON item.id = execution.evm_sweep_item_id
           AND item.session_id = execution.session_id
          JOIN public.evm_sweep_sessions AS session
            ON session.id = execution.session_id
          JOIN public.evm_sweep_fee_reservations AS reservation
            ON reservation.id = execution.fee_reservation_id
           AND reservation.evm_sweep_item_id = execution.evm_sweep_item_id
         WHERE execution.session_id = checked_session_id
           AND (
               (
                   execution.status = 'cancelled' AND NOT (
                       session.status = 'cancelled' AND
                       item.status = 'cancelled' AND
                       reservation.status = 'released'
                   )
               ) OR (
                   execution.status <> 'cancelled' AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'active'
                   )
               ) OR (
                   execution.status = 'failed' AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                   )
               ) OR (
                   (session.status <> 'planned' OR
                    item.status <> 'reserved' OR
                    reservation.status <> 'active') AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep execution, parent, and fee-hold lifecycle must change atomically before signing'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

CREATE FUNCTION public.check_evm_sweep_execution_parent_consistency()
RETURNS trigger
LANGUAGE plpgsql
SECURITY DEFINER
SET search_path = pg_catalog, public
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

CREATE CONSTRAINT TRIGGER evm_sweep_sessions_execution_consistency
AFTER INSERT OR UPDATE ON public.evm_sweep_sessions
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_execution_parent_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_items_execution_consistency
AFTER INSERT OR UPDATE ON public.evm_sweep_items
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_execution_parent_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_fee_reservations_execution_consistency
AFTER INSERT OR UPDATE ON public.evm_sweep_fee_reservations
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_execution_parent_consistency();

CREATE CONSTRAINT TRIGGER evm_sweep_leg_executions_parent_consistency
AFTER INSERT OR UPDATE ON public.evm_sweep_leg_executions
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW
EXECUTE FUNCTION public.check_evm_sweep_execution_parent_consistency();

CREATE FUNCTION public.validate_new_evm_sweep_reconciliation_case()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    current_execution_status TEXT;
    current_allocation_status TEXT;
    current_attempt_status TEXT;
    current_attempt_case_id UUID;
BEGIN
    IF NEW.generation <> 1 OR NEW.status <> 'pending' OR
       NEW.max_attempts <> 20 OR
       NEW.attempt_count <> 0 OR NEW.next_attempt_at IS NULL OR
       NEW.last_attempt_at IS NOT NULL OR NEW.lease_owner IS NOT NULL OR
       NEW.lease_acquired_at IS NOT NULL OR NEW.lease_expires_at IS NOT NULL OR
       NEW.lease_fencing_token <> 0 OR NEW.last_safe_error_code IS NOT NULL OR
       NEW.last_error_at IS NOT NULL OR NEW.attention_reason_code IS NOT NULL OR
       NEW.attention_requested_at IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep reconciliation case must start pending and unowned'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.status, allocation.status, attempt.status,
           attempt.reconciliation_case_id
      INTO current_execution_status, current_allocation_status,
           current_attempt_status, current_attempt_case_id
      FROM public.evm_sweep_leg_executions AS execution
      JOIN public.evm_sweep_signed_transaction_intents AS intent
        ON intent.id = NEW.signed_transaction_intent_id
       AND intent.evm_sweep_leg_execution_id = execution.id
       AND intent.blockchain_id = execution.blockchain_id
      JOIN public.evm_sweep_nonce_allocations AS allocation
        ON allocation.id = intent.evm_sweep_nonce_allocation_id
       AND allocation.evm_sweep_leg_execution_id = execution.id
       AND allocation.blockchain_id = execution.blockchain_id
      JOIN public.evm_sweep_broadcast_attempts AS attempt
        ON attempt.id = NEW.broadcast_attempt_id
       AND attempt.signed_transaction_intent_id = intent.id
       AND attempt.evm_sweep_leg_execution_id = execution.id
       AND attempt.blockchain_id = execution.blockchain_id
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.project_id = NEW.project_id
       AND execution.blockchain_id = NEW.blockchain_id
     FOR SHARE OF execution, allocation;
    IF NOT FOUND OR current_execution_status <> 'reconciliation_required' OR
       current_allocation_status <> 'reconciliation_required' OR
       current_attempt_status <> 'started' OR
       current_attempt_case_id IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep reconciliation case requires one ambiguous exact signed attempt'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_reconciliation_cases_insert_guard
BEFORE INSERT ON public.evm_sweep_reconciliation_cases
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_evm_sweep_reconciliation_case();

CREATE INDEX idx_evm_sweep_reconciliation_claim
    ON public.evm_sweep_reconciliation_cases(
        status, next_attempt_at, lease_expires_at, created_at, id
    )
    WHERE status IN ('pending','running','retry');

CREATE FUNCTION public.protect_evm_sweep_leg_execution()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    has_nonce_allocation BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep leg executions cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.fee_reservation_id IS DISTINCT FROM OLD.fee_reservation_id OR
       NEW.native_plan_id IS DISTINCT FROM OLD.native_plan_id OR
       NEW.erc20_plan_id IS DISTINCT FROM OLD.erc20_plan_id OR
       NEW.erc20_plan_leg_id IS DISTINCT FROM OLD.erc20_plan_leg_id OR
       NEW.plan_generation IS DISTINCT FROM OLD.plan_generation OR
       NEW.leg_ordinal IS DISTINCT FROM OLD.leg_ordinal OR
       NEW.kind IS DISTINCT FROM OLD.kind OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep leg execution identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep leg execution updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN ('failed','operator_attention','cancelled') AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep leg executions are immutable'
            USING ERRCODE = '55000';
    END IF;
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_sweep_nonce_allocations AS allocation
         WHERE allocation.evm_sweep_leg_execution_id = OLD.id
    ) INTO has_nonce_allocation;
    IF has_nonce_allocation AND OLD.status = 'signing' AND (
        NEW.status IN ('failed','cancelled') OR
        (
            NEW.status = 'signing' AND (
                NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
                NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
                NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
                NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
                NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at
            )
        )
    ) THEN
        RAISE EXCEPTION 'nonce-bearing EVM sweep execution cannot be reclaimed, failed, or cancelled'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND
         NEW.status IN ('signing','failed','cancelled')) OR
        (OLD.status = 'signing' AND
         NEW.status IN (
             'broadcast','reconciliation_required','failed',
             'operator_attention','cancelled'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN ('reconciliation_required','operator_attention')) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN ('broadcast','operator_attention'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep leg execution status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF OLD.status = 'signing' THEN
            IF NEW.lease_owner IS NOT DISTINCT FROM OLD.lease_owner AND
               NEW.lease_acquired_at IS NOT DISTINCT FROM OLD.lease_acquired_at AND
               NEW.lease_fencing_token = OLD.lease_fencing_token AND
               NEW.attempt_count = OLD.attempt_count AND
               NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
               OLD.lease_expires_at > clock_timestamp() AND
               NEW.lease_expires_at >= OLD.lease_expires_at AND
               NEW.lease_expires_at > clock_timestamp() THEN
                NULL; -- A live owner may only extend, never shorten, its lease.
            ELSIF NOT has_nonce_allocation AND
                  OLD.lease_expires_at <= clock_timestamp() AND
                  NEW.lease_fencing_token = OLD.lease_fencing_token + 1 AND
                  NEW.attempt_count = OLD.attempt_count + 1 AND
                  NEW.lease_acquired_at >= OLD.lease_expires_at AND
                  NEW.lease_expires_at > NEW.lease_acquired_at AND
                  NEW.last_attempt_at IS NOT DISTINCT FROM NEW.lease_acquired_at AND
                  NEW.updated_at >= NEW.lease_acquired_at THEN
                NULL; -- An expired, evidence-free preparation may be reclaimed.
            ELSE
                RAISE EXCEPTION 'invalid EVM sweep signing lease renewal or reclaim'
                    USING ERRCODE = '40001';
            END IF;
        ELSIF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
              NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
              NEW.lease_expires_at IS DISTINCT FROM OLD.lease_expires_at OR
              NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
              NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
              NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep execution ownership can change only through a fenced claim'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'queued' AND NEW.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.lease_acquired_at IS NULL OR
           NEW.lease_expires_at <= NEW.lease_acquired_at OR
           NEW.last_attempt_at IS DISTINCT FROM NEW.lease_acquired_at OR
           NEW.updated_at < NEW.lease_acquired_at THEN
            RAISE EXCEPTION 'EVM sweep preparation claim requires exact next fence and attempt'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep signing completion cannot rewrite its claim fence'
                USING ERRCODE = '40001';
        END IF;
        IF NEW.status IN ('broadcast','reconciliation_required','operator_attention') AND
           OLD.lease_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'expired EVM sweep signing owner cannot advance execution'
                USING ERRCODE = '40001';
        END IF;
        IF NEW.status IN ('failed','cancelled') AND has_nonce_allocation THEN
            RAISE EXCEPTION 'nonce-bearing EVM sweep execution cannot be failed or cancelled'
                USING ERRCODE = '55000';
        END IF;
    ELSIF NEW.lease_fencing_token <> OLD.lease_fencing_token OR
          NEW.attempt_count <> OLD.attempt_count OR
          NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
        RAISE EXCEPTION 'EVM sweep lifecycle transition cannot rewrite its claim fence'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_leg_executions_lifecycle_guard
BEFORE UPDATE OR DELETE ON public.evm_sweep_leg_executions
FOR EACH ROW
EXECUTE FUNCTION public.protect_evm_sweep_leg_execution();

CREATE FUNCTION public.protect_evm_sweep_broadcast_attempt()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep broadcast-attempt evidence is immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER evm_sweep_broadcast_attempts_immutable
BEFORE UPDATE OR DELETE ON public.evm_sweep_broadcast_attempts
FOR EACH ROW
EXECUTE FUNCTION public.protect_evm_sweep_broadcast_attempt();

CREATE FUNCTION public.validate_new_evm_sweep_broadcast_attempt()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    intent_fence BIGINT;
    current_status TEXT;
    current_fence BIGINT;
    current_owner TEXT;
    current_lease_expires_at TIMESTAMPTZ;
BEGIN
    SELECT execution_fencing_token
      INTO intent_fence
      FROM public.evm_sweep_signed_transaction_intents
     WHERE id = NEW.signed_transaction_intent_id
       AND evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
       AND blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR intent_fence IS DISTINCT FROM NEW.execution_fencing_token THEN
        RAISE EXCEPTION 'EVM sweep attempt fence must match its immutable signed intent'
            USING ERRCODE = '40001';
    END IF;

    IF NEW.reconciliation_case_id IS NULL AND
       NEW.reconciliation_fencing_token IS NULL THEN
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO current_status, current_fence, current_owner,
               current_lease_expires_at
          FROM public.evm_sweep_leg_executions
         WHERE id = NEW.evm_sweep_leg_execution_id
           AND blockchain_id = NEW.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR current_status <> 'signing' OR
           current_fence IS DISTINCT FROM NEW.execution_fencing_token OR
           current_owner IS DISTINCT FROM NEW.worker_id OR
           current_lease_expires_at IS NULL OR
           current_lease_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'EVM sweep attempt was created by a stale, expired, or non-signing worker'
                USING ERRCODE = '40001';
        END IF;
    ELSE
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO current_status, current_fence, current_owner,
               current_lease_expires_at
          FROM public.evm_sweep_reconciliation_cases
         WHERE id = NEW.reconciliation_case_id
           AND signed_transaction_intent_id = NEW.signed_transaction_intent_id
           AND evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
           AND blockchain_id = NEW.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR current_status <> 'running' OR
           current_fence IS DISTINCT FROM NEW.reconciliation_fencing_token OR
           current_owner IS DISTINCT FROM NEW.worker_id OR
           current_lease_expires_at IS NULL OR
           current_lease_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'EVM sweep attempt was created by a stale, expired, or non-running reconciliation worker'
                USING ERRCODE = '40001';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_broadcast_attempts_insert_guard
BEFORE INSERT ON public.evm_sweep_broadcast_attempts
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_evm_sweep_broadcast_attempt();

CREATE FUNCTION public.protect_evm_sweep_reconciliation_case()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
DECLARE
    db_now TIMESTAMPTZ := clock_timestamp();
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep reconciliation cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.broadcast_attempt_id IS DISTINCT FROM OLD.broadcast_attempt_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep reconciliation identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep reconciliation updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'operator_attention' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'operator-attention EVM sweep reconciliation is terminal'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status IN ('pending','retry') AND NEW.status = 'running') OR
        (OLD.status = 'running' AND
         NEW.status IN ('retry','operator_attention'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep reconciliation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF OLD.status = 'running' THEN
            IF NEW.lease_owner IS NOT DISTINCT FROM OLD.lease_owner AND
               NEW.lease_acquired_at IS NOT DISTINCT FROM OLD.lease_acquired_at AND
               NEW.lease_fencing_token = OLD.lease_fencing_token AND
               NEW.attempt_count = OLD.attempt_count AND
               NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
               OLD.lease_expires_at > db_now AND
               NEW.lease_expires_at >= OLD.lease_expires_at AND
               NEW.lease_expires_at > db_now THEN
                NULL; -- Live-owner heartbeat; a lease can only move forward.
            ELSIF OLD.lease_expires_at <= db_now AND
                  NEW.lease_fencing_token = OLD.lease_fencing_token + 1 AND
                  NEW.attempt_count = OLD.attempt_count + 1 AND
                  NEW.lease_acquired_at >= OLD.lease_expires_at AND
                  NEW.lease_expires_at > NEW.lease_acquired_at AND
                  NEW.last_attempt_at IS NOT DISTINCT FROM NEW.lease_acquired_at AND
                  NEW.next_attempt_at IS NULL AND
                  NEW.updated_at >= NEW.lease_acquired_at THEN
                NULL; -- Expired reconciliation ownership may be fenced forward.
            ELSE
                RAISE EXCEPTION 'invalid EVM sweep reconciliation heartbeat or reclaim'
                    USING ERRCODE = '40001';
            END IF;
        ELSIF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
              NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
              NEW.lease_expires_at IS DISTINCT FROM OLD.lease_expires_at OR
              NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
              NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
              NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation ownership can change only through a fenced claim'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status IN ('pending','retry') AND NEW.status = 'running' THEN
        IF OLD.next_attempt_at IS NULL OR OLD.next_attempt_at > db_now OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.lease_acquired_at IS NULL OR
           NEW.lease_expires_at <= NEW.lease_acquired_at OR
           NEW.last_attempt_at IS DISTINCT FROM NEW.lease_acquired_at OR
           NEW.next_attempt_at IS NOT NULL OR
           NEW.updated_at < NEW.lease_acquired_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation claim requires due work and exact next fence'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'running' AND NEW.status = 'retry' THEN
        IF OLD.lease_expires_at <= db_now OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
           NEW.next_attempt_at IS NULL OR NEW.next_attempt_at < db_now OR
           NEW.last_safe_error_code IS NULL OR
           btrim(NEW.last_safe_error_code) = '' OR
           NEW.last_error_at IS NULL THEN
            RAISE EXCEPTION 'live EVM sweep reconciliation owner must schedule a classified retry'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'running' AND NEW.status = 'operator_attention' THEN
        IF OLD.lease_expires_at <= db_now OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'live EVM sweep reconciliation owner must request attention'
                USING ERRCODE = '40001';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_reconciliation_lifecycle_guard
BEFORE UPDATE OR DELETE ON public.evm_sweep_reconciliation_cases
FOR EACH ROW
EXECUTE FUNCTION public.protect_evm_sweep_reconciliation_case();

CREATE VIEW public.active_evm_nonce_lanes AS
SELECT allocation.nonce_state_id,
       allocation.blockchain_id,
       allocation.address,
       'withdrawal'::text AS owner_kind,
       allocation.withdrawal_id AS owner_id
  FROM public.evm_nonce_allocations AS allocation
 WHERE allocation.status IN (
     'allocated','signed','broadcast','reconciliation_required'
 )
UNION ALL
SELECT allocation.nonce_state_id,
       allocation.blockchain_id,
       allocation.address,
       'sweep'::text AS owner_kind,
       allocation.evm_sweep_leg_execution_id AS owner_id
  FROM public.evm_sweep_nonce_allocations AS allocation
 WHERE allocation.status IN (
     'allocated','signed','broadcast','reconciliation_required',
     'operator_attention'
 );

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

-- Migration 24 closed default privileges, so every m26 grant is explicit.
REVOKE ALL PRIVILEGES ON TABLE
    public.evm_sweep_leg_executions,
    public.evm_sweep_nonce_allocations,
    public.evm_sweep_signed_transaction_intents,
    public.evm_sweep_broadcast_attempts,
    public.evm_sweep_reconciliation_cases,
    public.active_evm_nonce_lanes,
    public.active_evm_address_lanes
FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;

REVOKE ALL PRIVILEGES ON FUNCTION
    public.guard_evm_outbound_nonce_family(),
    public.allocate_evm_sweep_account_nonce(),
    public.protect_evm_sweep_nonce_allocation(),
    public.validate_new_evm_sweep_leg_execution(),
    public.validate_new_evm_sweep_signed_intent(),
    public.reject_evm_sweep_signed_intent_mutation(),
    public.assert_evm_sweep_execution_parent_consistency(UUID),
    public.check_evm_sweep_execution_parent_consistency(),
    public.protect_evm_sweep_leg_execution(),
    public.protect_evm_sweep_broadcast_attempt(),
    public.validate_new_evm_sweep_broadcast_attempt(),
    public.validate_new_evm_sweep_reconciliation_case(),
    public.protect_evm_sweep_reconciliation_case()
FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;

GRANT SELECT ON TABLE
    public.active_evm_address_lanes,
    public.active_evm_nonce_lanes
TO fiatless_runtime;

GRANT SELECT ON TABLE
    public.evm_account_nonce_states,
    public.evm_sweep_leg_executions,
    public.evm_sweep_nonce_allocations,
    public.evm_sweep_signed_transaction_intents,
    public.evm_sweep_broadcast_attempts,
    public.evm_sweep_reconciliation_cases,
    public.active_evm_address_lanes,
    public.active_evm_nonce_lanes
TO fiatless_sweep_writer;

GRANT INSERT (
    id, blockchain_id, address, next_nonce, observed_pending_nonce,
    observed_at, observed_block_position, version, metadata,
    created_at, updated_at
) ON public.evm_account_nonce_states TO fiatless_sweep_writer;

GRANT UPDATE (
    next_nonce, observed_pending_nonce, observed_at, observed_block_position,
    version, metadata, updated_at
) ON public.evm_account_nonce_states TO fiatless_sweep_writer;

GRANT INSERT (
    id, evm_sweep_item_id, session_id, project_id, blockchain_id,
    chain_asset_id, fee_reservation_id, native_plan_id, erc20_plan_id,
    erc20_plan_leg_id, plan_generation, leg_ordinal, kind,
    source_address, destination_address, status, lease_fencing_token,
    attempt_count, max_attempts, created_by, metadata, created_at, updated_at
) ON public.evm_sweep_leg_executions TO fiatless_sweep_writer;

GRANT UPDATE (
    status, lease_owner, lease_acquired_at, lease_expires_at,
    lease_fencing_token, attempt_count, last_attempt_at,
    failure_code, attention_reason_code, attention_requested_at,
    cancelled_by, cancel_reason_code, cancelled_at, metadata, updated_at
) ON public.evm_sweep_leg_executions TO fiatless_sweep_writer;

GRANT INSERT (
    id, nonce_state_id, blockchain_id, address,
    evm_sweep_leg_execution_id, execution_fencing_token,
    generation, allocated_by, status, signed_at, broadcast_at,
    terminal_at, metadata, created_at, updated_at
) ON public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

GRANT UPDATE (
    status, signed_at, broadcast_at, terminal_at, metadata, updated_at
) ON public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

GRANT INSERT (
    id, evm_sweep_leg_execution_id, evm_sweep_nonce_allocation_id,
    evm_sweep_item_id, blockchain_id, signing_generation,
    execution_fencing_token, protocol, protocol_identity, tx_hash,
    signed_transaction_bytes, signed_transaction_sha256, serializer,
    signer_key_reference, signer_key_version, signed_by, signed_at, created_at
) ON public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

GRANT INSERT (
    id, signed_transaction_intent_id, evm_sweep_leg_execution_id,
    blockchain_id, attempt_number, attempt_token,
    execution_fencing_token, reconciliation_case_id,
    reconciliation_fencing_token, provider, worker_id, status,
    safe_context, started_at, created_at
) ON public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

GRANT INSERT (
    id, project_id, blockchain_id, evm_sweep_leg_execution_id,
    signed_transaction_intent_id, broadcast_attempt_id, generation,
    reason_code, status, attempt_count, max_attempts, next_attempt_at,
    last_attempt_at, lease_owner, lease_acquired_at, lease_expires_at,
    lease_fencing_token, last_safe_error_code, last_error_at, safe_context,
    attention_reason_code, attention_requested_at, created_by,
    created_at, updated_at
) ON public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

GRANT UPDATE (
    status, attempt_count, next_attempt_at, last_attempt_at,
    lease_owner, lease_acquired_at, lease_expires_at, lease_fencing_token,
    last_safe_error_code, last_error_at, safe_context,
    attention_reason_code, attention_requested_at, updated_at
) ON public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

COMMIT;
