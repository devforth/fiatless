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

-- A payout's nonce is proven taken only at a block no reorg its scanner follows can take back, and a failed payout
-- whose own bytes land anyway is an incident.

-- The deepest reorg the recording process's scanner follows; 0 claims only the confirmation policy.
ALTER TABLE public.evm_nonce_consumption_proofs
    ADD COLUMN followed_reorg_depth bigint NOT NULL DEFAULT 0;

ALTER TABLE public.evm_nonce_consumption_proofs
    ADD CONSTRAINT ck_evm_nonce_consumption_proofs_depth CHECK (followed_reorg_depth >= 0);

-- The newest position a proof may stand at: confirmed, and below every block a rewind of that depth can revert.
CREATE FUNCTION public.evm_nonce_proof_position(checked_blockchain_id uuid, followed_reorg_depth bigint)
    RETURNS bigint
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT LEAST(confirmed.position, checkpoint.next_position - followed_reorg_depth - 1)
      FROM (SELECT public.evm_confirmed_position(checked_blockchain_id) AS position) AS confirmed
      JOIN public.chain_sync_checkpoints AS checkpoint
        ON checkpoint.blockchain_id = checked_blockchain_id
       AND checkpoint.stream = 'live:evm:canonical:v1'
     WHERE confirmed.position IS NOT NULL
       AND followed_reorg_depth IS NOT NULL;
$$;

ALTER FUNCTION public.evm_nonce_proof_position(checked_blockchain_id uuid, followed_reorg_depth bigint)
    OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.evm_nonce_proof_position(checked_blockchain_id uuid, followed_reorg_depth bigint)
    FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_nonce_proof_position(checked_blockchain_id uuid, followed_reorg_depth bigint)
    TO fiatless_runtime;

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
    ) OR (NEW.block_position <= public.evm_nonce_proof_position(
              NEW.blockchain_id, NEW.followed_reorg_depth)) IS NOT TRUE THEN
        RAISE EXCEPTION 'a nonce is proven consumed only at a canonical block the chain has confirmed, below its followed reorg depth'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- A payout's nonce: only a proof that names the depth its scanner follows, at a block still below it.
CREATE FUNCTION public.evm_payout_nonce_consumed_elsewhere(
    checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text
) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.evm_nonce_consumption_proofs AS proof
                 JOIN public.chain_blocks AS block
                   ON block.id = proof.block_id
                  AND block.blockchain_id = proof.blockchain_id
                  AND block.position = proof.block_position
                  AND block.block_hash = proof.block_hash
                  AND block.status = 'canonical'
                WHERE proof.blockchain_id = checked_blockchain_id
                  AND proof.address = lower(checked_address)
                  AND proof.nonce = checked_nonce
                  AND proof.followed_reorg_depth > 0
                  AND proof.block_position <= public.evm_nonce_proof_position(
                      proof.blockchain_id, proof.followed_reorg_depth)
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.chain_transactions AS landed
                WHERE landed.blockchain_id = checked_blockchain_id
                  AND landed.tx_hash = own_tx_hash
                  AND landed.state <> 'reverted'
           );
$$;

ALTER FUNCTION public.evm_payout_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text)
    OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.evm_payout_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text)
    FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_payout_nonce_consumed_elsewhere(checked_blockchain_id uuid, checked_address text, checked_nonce numeric, own_tx_hash text)
    TO fiatless_runtime;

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
    -- Version 91: replaced only on a proof below the reorg depth the payout's scanner follows.
    IF NEW.status = 'replaced' AND OLD.status IS DISTINCT FROM 'replaced' AND NOT EXISTS (
        SELECT 1
          FROM public.signed_transaction_intents AS intent
         WHERE intent.evm_nonce_allocation_id = OLD.id
           AND intent.withdrawal_id = OLD.withdrawal_id
           AND public.evm_payout_nonce_consumed_elsewhere(OLD.blockchain_id, OLD.address, OLD.nonce, intent.tx_hash)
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

-- A failed payout's own transaction confirmed after all: the treasury paid what the ledger gave back.
ALTER TABLE public.treasury_incidents
    DROP CONSTRAINT ck_treasury_incidents_kind;

ALTER TABLE public.treasury_incidents
    ADD CONSTRAINT ck_treasury_incidents_kind
    CHECK (kind IN ('outside_outflow', 'reserved_input_spent', 'fee_hold_overrun', 'transfer_shortfall',
                    'failed_payout_landed'));

COMMIT;
