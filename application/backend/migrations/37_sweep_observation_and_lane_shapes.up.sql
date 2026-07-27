-- Migration 37 — the address lane mutex learns the chain family.
--
-- Found by re-sweeping every `^0x` literal in the schema after 36 landed, rather
-- than by a test: this is a lock-time refusal on a path no EVM test exercises
-- differently, so nothing was failing.
--
-- acquire_evm_address_lane_lock is the MUTEX. It is what stops a withdrawal and a
-- sweep signing from the same treasury address at once. It hard-refused any
-- address that was not `^0x[0-9a-f]{40}$` AND required
-- `checked_address = lower(checked_address)` -- and a Tron address is mixed-case
-- base58check, so it failed BOTH tests. Migration 35 fixed the companion view,
-- active_evm_address_lanes, to stop folding case; it did not fix this function,
-- so the two halves of the mutex disagreed.
--
-- The advisory-lock KEY is deliberately unchanged. See the comment at the
-- PERFORM below: changing a lock key in a single migration splits the mutex
-- across a rolling deploy, silently.
--
-- What this migration deliberately does NOT do: widen any hash CHECK. Tron's own
-- RPC returns bare 64-hex ids, so a union looks necessary; it is not, because
-- internal/chainsync/tron/rpc_source.go prefixes every block and transaction
-- hash with 0x before it reaches the database, and internal/tronoutbound has
-- shipped Tron withdrawals against 0x-only CHECKs since migration 32. Admitting
-- a bare-hex spelling would mean two spellings of one identity, and a row in the
-- bare form could never join chain_blocks or chain_transactions.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 37 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Only the lock function changes, so no table is rewritten and no table lock is
-- needed. CREATE OR REPLACE FUNCTION takes its own lock on the function.

-- ── The address lane mutex learns the family ────────────────────────────
--
-- The function keeps its name. Renaming it would mean editing every caller and
-- both GRANT lists for no behavioural gain, and the name is already a misnomer
-- in the same way the package's is -- see docs/adr/0010.
--
-- Note the explicit `public.` qualification on the catalog reads. The original
-- carried `SET search_path = pg_catalog` deliberately, so an unqualified
-- reference to a public table would not resolve. That setting is kept: it is
-- what stops a caller's search_path from redirecting this function's reads.
CREATE OR REPLACE FUNCTION public.acquire_evm_address_lane_lock(
    checked_blockchain_id UUID,
    checked_address TEXT
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
DECLARE
    lane_namespace TEXT;
    address_pattern TEXT;
    burn_address TEXT;
    folds_case BOOLEAN;
BEGIN
    IF checked_blockchain_id IS NULL OR checked_address IS NULL THEN
        RAISE EXCEPTION 'invalid outbound address lane identity'
            USING ERRCODE = '23514';
    END IF;

    SELECT runtime.namespace
      INTO lane_namespace
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = checked_blockchain_id;
    -- Exactly one, not "at least one". A blockchain carrying two runtime
    -- identities has no single family, and picking either would decide the
    -- address fold -- and therefore the lock key -- by row order.
    IF NOT FOUND THEN
        RAISE EXCEPTION 'address lane requires a runtime identity for the network'
            USING ERRCODE = '23503';
    END IF;

    -- The same facts the Go ProtocolProfile carries. They are restated here
    -- rather than read from a table because this function must keep working
    -- during a migration that has not yet populated such a table, and because
    -- an advisory-lock helper that could fail on a missing config row would take
    -- no lock at all -- which reads as success.
    IF lane_namespace = 'eip155' THEN
        address_pattern := '^0x[0-9a-f]{40}$';
        burn_address := '0x0000000000000000000000000000000000000000';
        folds_case := TRUE;
    ELSIF lane_namespace = 'tron' THEN
        address_pattern := '^T[1-9A-HJ-NP-Za-km-z]{33}$';
        burn_address := 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb';
        folds_case := FALSE;
    ELSE
        -- Fail closed. An unknown family must not fall through to taking a lock
        -- on an unvalidated string: that would grant the lane to a caller whose
        -- address nothing has checked.
        RAISE EXCEPTION 'address lane does not support namespace %', lane_namespace
            USING ERRCODE = '23514';
    END IF;

    -- The caller must pass the canonical stored form. This is a stricter check
    -- than folding here would be, and deliberately so: if this function folded
    -- silently, a caller passing a checksummed EVM address would take the right
    -- lock while writing the unfolded form into its own rows, and the mismatch
    -- would surface much later as a row that matches no lane.
    IF folds_case AND checked_address <> lower(checked_address) THEN
        RAISE EXCEPTION 'address lane requires the canonical lowercase form on namespace %',
            lane_namespace
            USING ERRCODE = '23514';
    END IF;
    IF checked_address !~ address_pattern OR checked_address = burn_address THEN
        RAISE EXCEPTION 'invalid % address lane identity', lane_namespace
            USING ERRCODE = '23514';
    END IF;

    -- The key is BYTE-IDENTICAL to migration 25's. Do not add the namespace to
    -- it, however tempting: an advisory lock is only a mutex between callers that
    -- compute the same key, so changing the derivation means that during a
    -- rolling deploy a replica on the old code and one on the new code take
    -- DIFFERENT locks on the same address and neither blocks the other. The
    -- window is short and the failure is silent -- two signers on one address --
    -- which is the worst combination available.
    --
    -- The namespace would add nothing anyway: checked_blockchain_id already
    -- scopes the key to one network, and a network has exactly one runtime
    -- identity, so two families can never share a key.
    PERFORM pg_advisory_xact_lock(hashtextextended(
        'evm-outbound-lane:' || checked_blockchain_id::text || ':' || checked_address,
        0
    ));
END;
$$;

COMMIT;
