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

-- Rollback: proofs below the followed reorg depth and the failed-payout incident. The lock and the evidence guard
-- are version 33's, unchanged: the head's down is the first statement of any rollback.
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

ALTER TABLE public.treasury_incidents
    DROP CONSTRAINT ck_treasury_incidents_kind;

ALTER TABLE public.treasury_incidents
    ADD CONSTRAINT ck_treasury_incidents_kind
    CHECK (kind IN ('outside_outflow', 'reserved_input_spent', 'fee_hold_overrun', 'transfer_shortfall'));

CREATE OR REPLACE FUNCTION public.protect_evm_nonce_allocation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM nonce allocations cannot be deleted or reused'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.nonce_state_id IS DISTINCT FROM OLD.nonce_state_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.nonce IS DISTINCT FROM OLD.nonce OR
       NEW.allocation_fencing_token IS DISTINCT FROM OLD.allocation_fencing_token OR
       NEW.withdrawal_fencing_token IS DISTINCT FROM OLD.withdrawal_fencing_token OR
       NEW.allocated_by IS DISTINCT FROM OLD.allocated_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM nonce allocation identity and fences are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('confirmed', 'replaced') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM nonce allocations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.signed_at IS NOT NULL AND NEW.signed_at IS DISTINCT FROM OLD.signed_at THEN
        RAISE EXCEPTION 'EVM nonce allocation signed timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.broadcast_at IS NOT NULL AND NEW.broadcast_at IS DISTINCT FROM OLD.broadcast_at THEN
        RAISE EXCEPTION 'EVM nonce allocation broadcast timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    -- Version 53: replaced only on proof that another transaction took the nonce and these bytes never landed.
    IF NEW.status = 'replaced' AND OLD.status IS DISTINCT FROM 'replaced' AND NOT EXISTS (
        SELECT 1
          FROM public.signed_transaction_intents AS intent
         WHERE intent.evm_nonce_allocation_id = OLD.id
           AND intent.withdrawal_id = OLD.withdrawal_id
           AND public.evm_nonce_consumed_elsewhere(OLD.blockchain_id, OLD.address, OLD.nonce, intent.tx_hash)
    ) THEN
        RAISE EXCEPTION 'an EVM nonce allocation is replaced only on proof that another transaction took its nonce'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'allocated' AND NEW.status IN ('signed', 'reconciliation_required')) OR
        (OLD.status = 'signed' AND NEW.status IN ('broadcast', 'reconciliation_required')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirmed', 'replaced', 'reconciliation_required')) OR
        (OLD.status = 'reconciliation_required' AND NEW.status IN ('signed', 'broadcast', 'confirmed', 'replaced'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM nonce allocation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

DROP FUNCTION public.evm_payout_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text);

CREATE OR REPLACE FUNCTION public.guard_evm_nonce_consumption_proof() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'a nonce consumption proof is evidence and never changes'
            USING ERRCODE = '55000';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM public.chain_blocks AS block
         WHERE block.id = NEW.block_id
           AND block.blockchain_id = NEW.blockchain_id
           AND block.position = NEW.block_position
           AND block.block_hash = NEW.block_hash
           AND block.status = 'canonical'
    ) OR (NEW.block_position <= public.evm_confirmed_position(NEW.blockchain_id)) IS NOT TRUE THEN
        RAISE EXCEPTION 'a nonce is proven consumed only at a canonical block the chain has confirmed'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

DROP FUNCTION public.evm_nonce_proof_position(checked_blockchain_id uuid, followed_reorg_depth bigint);

ALTER TABLE public.evm_nonce_consumption_proofs
    DROP CONSTRAINT ck_evm_nonce_consumption_proofs_depth;

ALTER TABLE public.evm_nonce_consumption_proofs
    DROP COLUMN followed_reorg_depth;

COMMIT;
