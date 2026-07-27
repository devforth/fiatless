BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 35 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 35 — the sweep signing lane admits a non-EVM protocol.
--
-- Every silent hazard in generalising the sweep lane lives in this migration,
-- so it is deliberately narrow and each decision is recorded.
--
-- THE CENTRAL DESIGN CHOICE: the nonce allocation row STAYS on every chain, and
-- only its `nonce` becomes nullable-by-protocol.
--
-- Tron has no nonce — its replay protection is a reference block plus an
-- expiration baked into the signed bytes. The tempting simplification is
-- therefore to drop the allocation row for Tron and retarget the things that
-- depend on it. That is rejected, twice over:
--
--   * `evm_sweep_signed_transaction_intents.evm_sweep_nonce_allocation_id`
--     must stay NOT NULL. `assert_evm_sweep_broadcast_state_consistency`
--     (migration 30) reaches the intent through an INNER JOIN on that column
--     and then `IF NOT FOUND THEN RETURN` — so a NULL would make the barrier
--     exit SUCCESSFULLY having enforced nothing at all: not exactly-one-signed
--     intent, not the mandatory initial broadcast attempt, not the
--     settled/confirmed pairing. A leg could reach `settled` with no proof it
--     ever reached a chain.
--   * `has_nonce_allocation` (migration 30) must keep meaning "an allocation
--     row exists", not "a signed intent exists". The allocation row is created
--     strictly BEFORE the intent, so retargeting it moves the barrier later and
--     re-opens the reclaim path for an EVM execution that has already burned a
--     nonce — a double broadcast, with the fee charged twice.
--
-- What the row still does on a nonce-less chain is the part that matters: it is
-- the ADDRESS LANE. Only one non-terminal allocation may exist per nonce-state
-- row (`uq_evm_sweep_nonce_allocations_one_nonterminal`), which is what stops
-- two sweeps signing from the same treasury at once. Tron needs that guarantee
-- more than EVM does, not less: two Tron transactions from one address with
-- different reference blocks are both valid and both can land.

-- ── 1. The allocation row becomes protocol-shaped ──────────────────────────
ALTER TABLE public.evm_sweep_nonce_allocations
    ALTER COLUMN nonce DROP NOT NULL;

DO $$
DECLARE
    located TEXT;
BEGIN
    SELECT constraint_row.conname INTO located
      FROM pg_constraint AS constraint_row
      JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
     WHERE relation.relname = 'evm_sweep_nonce_allocations'
       AND constraint_row.contype = 'c'
       AND pg_get_constraintdef(constraint_row.oid) LIKE '%address ~%'
       AND pg_get_constraintdef(constraint_row.oid) LIKE '%[0-9a-f]{40}%';
    IF located IS NULL THEN
        RAISE EXCEPTION 'no hex address CHECK located on evm_sweep_nonce_allocations'
            USING ERRCODE = '23514';
    END IF;
    EXECUTE format(
        'ALTER TABLE public.evm_sweep_nonce_allocations DROP CONSTRAINT %I', located);
END;
$$;

ALTER TABLE public.evm_sweep_nonce_allocations
    ADD CONSTRAINT ck_evm_sweep_nonce_allocations_address_shape CHECK (
        (
            address ~ '^0x[0-9a-f]{40}$' AND
            address <> '0x0000000000000000000000000000000000000000'
        ) OR (
            address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$' AND
            address <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb'
        )
    );

-- A nonce is required exactly when the protocol has one. Without this,
-- `nonce NUMERIC` merely being nullable would let an EVM allocation carry NULL
-- and lose its replay fence silently.
ALTER TABLE public.evm_sweep_nonce_allocations
    ADD CONSTRAINT ck_evm_sweep_nonce_allocations_nonce_by_shape CHECK (
        (address ~ '^0x[0-9a-f]{40}$' AND nonce IS NOT NULL) OR
        (address !~ '^0x[0-9a-f]{40}$' AND nonce IS NULL)
    );

-- The signed intent may now describe a Tron transaction. tx_hash is left
-- untouched on purpose: the Tron builder already emits '0x' + 64 hex, so the
-- existing tight CHECK holds and does not need weakening.
DO $$
DECLARE
    located TEXT;
BEGIN
    SELECT constraint_row.conname INTO located
      FROM pg_constraint AS constraint_row
      JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
     WHERE relation.relname = 'evm_sweep_signed_transaction_intents'
       AND constraint_row.contype = 'c'
       AND pg_get_constraintdef(constraint_row.oid) LIKE '%protocol%';
    IF located IS NULL THEN
        RAISE EXCEPTION 'no protocol CHECK located on evm_sweep_signed_transaction_intents'
            USING ERRCODE = '23514';
    END IF;
    EXECUTE format(
        'ALTER TABLE public.evm_sweep_signed_transaction_intents DROP CONSTRAINT %I',
        located);
END;
$$;

ALTER TABLE public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT ck_evm_sweep_signed_intents_protocol CHECK (
        protocol IN ('evm', 'tron')
    );

-- ── 2. The allocator stops assigning a nonce it does not have ──────────────
--
-- Every check in the original is preserved verbatim: the execution must be in
-- `signing` under a live, matching lease; the address must equal the
-- execution's source; the fee hold must be active; the address lane must still
-- be owned. Those are chain-neutral money guards.
--
-- Two things change, both only for a non-EVM address:
--
--   * `nonce` is left NULL rather than taken from the cursor, and `next_nonce`
--     is NOT advanced — there is no nonce to consume.
--   * `version` IS still advanced. This is not cosmetic:
--     `uq_evm_sweep_nonce_allocations_fence UNIQUE (nonce_state_id,
--     allocation_fencing_token)` derives the fence from `version + 1`, so
--     leaving version alone would make the SECOND allocation on that address
--     collide with the terminalised first one.
--
-- The `FOR UPDATE` on the nonce-state row is kept for every chain. That lock,
-- not the nonce, is what serialises concurrent signings on one address.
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
    uses_account_nonce BOOLEAN;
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

    -- The address shape is the protocol discriminator, and it is the same value
    -- the CHECK constraints key on, so the two can never disagree.
    uses_account_nonce := NEW.address ~ '^0x[0-9a-f]{40}$';

    IF uses_account_nonce THEN
        IF current_nonce >= 18446744073709551615::numeric THEN
            RAISE EXCEPTION 'EVM account nonce exhausted uint64 range'
                USING ERRCODE = '22003';
        END IF;
        NEW.nonce := current_nonce;
    ELSE
        NEW.nonce := NULL;
    END IF;
    NEW.allocation_fencing_token := current_version + 1;

    UPDATE public.evm_account_nonce_states
       SET next_nonce = CASE
               WHEN uses_account_nonce THEN current_nonce + 1
               ELSE next_nonce
           END,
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

-- ── 3. The signed intent's identity is compared per protocol ───────────────
--
-- The original asserted the persisted protocol identity carried the allocated
-- nonce. On Tron there is no nonce to carry; what pins the transaction is its
-- reference block and expiration, exactly as the Tron withdrawal lane
-- (migration 32) already established. Comparing `->>'nonce'` against a NULL
-- allocation would compare NULL to NULL — IS DISTINCT FROM says they are the
-- same, so the check would pass while asserting nothing.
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
    -- Restated verbatim from migration 26. A CREATE OR REPLACE replaces the
    -- WHOLE body, so omitting this half would silently delete the guard that
    -- refuses an intent created by a stale, expired or non-signing worker.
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
    IF NEW.protocol_identity ->> 'from_address' IS DISTINCT FROM allocated_address THEN
        RAISE EXCEPTION 'signed sweep protocol identity must match its allocated source address'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.protocol = 'evm' THEN
        IF allocated_nonce IS NULL THEN
            RAISE EXCEPTION 'an EVM sweep intent requires an allocated nonce'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.protocol_identity ->> 'nonce' IS DISTINCT FROM allocated_nonce::text THEN
            RAISE EXCEPTION 'signed EVM sweep protocol identity must match its allocated nonce'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.protocol = 'tron' THEN
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'a Tron sweep intent must not carry an account nonce'
                USING ERRCODE = '23514';
        END IF;
        -- Tron's replay protection is the reference block plus the expiration,
        -- so those are what must be pinned into the signed evidence.
        IF NEW.protocol_identity ->> 'ref_block_number' IS NULL OR
           NEW.protocol_identity ->> 'expiration_ms' IS NULL THEN
            RAISE EXCEPTION 'a Tron sweep intent must pin its reference block and expiration'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported sweep intent protocol %', NEW.protocol
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- ── 4. A nonce-state row may exist for a non-EVM network ───────────────────
--
-- The row is the address lane on every chain, so the network restriction has to
-- admit the chains that use it. It stays an allowlist rather than becoming
-- permissive: an unknown chain code is still refused.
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
        chain_code IN ('ethereum', 'bsc', 'tron') OR
        chain_code ~ '^evm-[1-9][0-9]*$' OR
        chain_code ~ '^tron-[a-z0-9-]+$'
    ) THEN
        RAISE EXCEPTION 'account nonce state requires a supported EVM or Tron network'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- ── 5. The address lane stops case-folding a case-sensitive address ────────
--
-- Only the withdrawal-signing arm folded, because an EVM address compares
-- case-insensitively. Base58check does not: `lower()` on a Tron address
-- produces a string that is not a valid address and that no sweep arm could
-- ever equal. The lane is the mutex that stops a withdrawal and a sweep signing
-- from the same treasury at once, so a folded entry does not merely fail to
-- match — it means the mutex SILENTLY DOES NOT MUTEX.
--
-- The join is a LEFT JOIN and the CASE falls through to the raw address: a
-- network with no runtime identity still registers its lane, which is the
-- conservative direction.
CREATE OR REPLACE VIEW public.active_evm_address_lanes AS
SELECT DISTINCT lane.blockchain_id, lane.address, lane.owner_kind, lane.owner_id
  FROM (
        SELECT withdrawal.blockchain_id,
               CASE
                   WHEN runtime.namespace = 'eip155'
                       THEN lower(signer.main_address)
                   ELSE signer.main_address
               END::text AS address,
               'withdrawal'::text AS owner_kind,
               withdrawal.id AS owner_id
          FROM public.withdrawals AS withdrawal
          JOIN public.chain_signer_bindings AS signer
            ON signer.blockchain_id = withdrawal.blockchain_id
          LEFT JOIN public.chain_runtime_identities AS runtime
            ON runtime.blockchain_id = withdrawal.blockchain_id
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
