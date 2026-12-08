-- Rule: one signer at a time per sending address: a payout or sweep takes the lock of its network and canonical
--   address before it signs, and an address of the wrong shape, case or family, or a burn address, takes none.
-- Mechanism: advisory lock, per transaction, keyed 'evm-outbound-lane:' || network || ':' || address; the key never
--   changes, or two releases would take different locks on one address.
-- Without it: two lanes could sign from one address at once and spend one nonce or sequence twice.
CREATE OR REPLACE FUNCTION public.acquire_address_lane_lock(checked_blockchain_id uuid, checked_address text) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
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
    ELSIF lane_namespace = 'solana' THEN
        -- base58, compared exactly. The 35-character floor is the same one the
        -- CHECK constraints above use, and it is what makes the all-zero pubkey
        -- '11111111111111111111111111111111' unreachable here on shape alone;
        -- burn_address therefore carries the incinerator, the other address a
        -- sweep must never name.
        address_pattern := '^[1-9A-HJ-NP-Za-km-z]{35,44}$';
        burn_address := '1nc1nerator11111111111111111111111111111111';
        folds_case := FALSE;
    ELSIF lane_namespace = 'xrpl' THEN
        -- base58check with Ripple's alphabet, which is a PERMUTATION of the same
        -- 58 characters, so the character class is identical to Tron's and
        -- Solana's. Compared exactly: two XRPL addresses differing only in case
        -- are two different accounts.
        --
        -- burn_address holds ACCOUNT_ZERO. Unlike Solana, the length band does
        -- NOT exclude it -- 27 characters sits inside 25..35 -- so this is the
        -- only thing keeping the null account off the lane. ACCOUNT_ONE is not
        -- named here for the reason burn_address holds exactly one value; it is
        -- excluded by the CHECK constraints above, which is where a lane
        -- identity has to survive being written down.
        address_pattern := '^r[1-9A-HJ-NP-Za-km-z]{24,34}$';
        burn_address := 'rrrrrrrrrrrrrrrrrrrrrhoLvTp';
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

    -- The key is BYTE-IDENTICAL to every earlier version's. Do not add the namespace to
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

COMMENT ON FUNCTION public.acquire_address_lane_lock(checked_blockchain_id uuid, checked_address text) IS
    'Rule: one signer at a time per sending address: a payout or sweep takes the lock of its network and canonical '
    'address before it signs, and an address of the wrong shape, case or family, or a burn address, takes none. '
    'Mechanism: advisory lock, per transaction, keyed ''evm-outbound-lane:'' || network || '':'' || address; the '
    'key never changes, or two releases would take different locks on one address. Without it: two lanes could sign'
    ' from one address at once and spend one nonce or sequence twice.';

REVOKE ALL ON FUNCTION public.acquire_address_lane_lock(checked_blockchain_id uuid, checked_address text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.acquire_address_lane_lock(checked_blockchain_id uuid, checked_address text) TO fiatless_runtime;
