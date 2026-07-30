BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 8 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- v1 baseline version 8 — functions triggers views constraints grants.
--
-- Part of the compact baseline that replaced versions 1-112. The audited
-- pre-squash stream is tag legacy-migration-baseline-v0; this file is the
-- END STATE of the objects it owns, not a replay of how they got there.

--
-- Name: acquire_evm_address_lane_lock(uuid, text); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.acquire_evm_address_lane_lock(checked_blockchain_id uuid, checked_address text) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $_$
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
$_$;


ALTER FUNCTION public.acquire_evm_address_lane_lock(checked_blockchain_id uuid, checked_address text) OWNER TO fiatless_schema_owner;

--
-- Name: allocate_evm_account_nonce(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.allocate_evm_account_nonce() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    current_nonce NUMERIC;
    current_version BIGINT;
    current_withdrawal_status VARCHAR(16);
    current_withdrawal_fence BIGINT;
    current_withdrawal_owner VARCHAR(255);
    current_lease_expires_at TIMESTAMPTZ;
BEGIN
    IF NEW.status <> 'allocated' THEN
        RAISE EXCEPTION 'new EVM nonce allocation must start allocated'
            USING ERRCODE = '23514';
    END IF;
    SELECT status, lease_fencing_token, lease_owner, lease_expires_at
      INTO current_withdrawal_status, current_withdrawal_fence, current_withdrawal_owner,
           current_lease_expires_at
      FROM withdrawals
     WHERE id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR current_withdrawal_status <> 'signing' OR
       current_withdrawal_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_withdrawal_owner IS DISTINCT FROM NEW.allocated_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'EVM nonce allocation was attempted by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT next_nonce, version
      INTO current_nonce, current_version
      FROM evm_account_nonce_states
     WHERE id = NEW.nonce_state_id
       AND blockchain_id = NEW.blockchain_id
       AND address = NEW.address
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state identity does not match allocation'
            USING ERRCODE = '23503';
    END IF;

    NEW.nonce := current_nonce;
    NEW.allocation_fencing_token := current_version + 1;
    UPDATE evm_account_nonce_states
       SET next_nonce = current_nonce + 1,
           version = current_version + 1,
           updated_at = clock_timestamp()
     WHERE id = NEW.nonce_state_id
       AND version = current_version;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM nonce state changed during allocation'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.allocate_evm_account_nonce() OWNER TO fiatless_schema_owner;

--
-- Name: allocate_evm_sweep_account_nonce(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.allocate_evm_sweep_account_nonce() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $_$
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
$_$;


ALTER FUNCTION public.allocate_evm_sweep_account_nonce() OWNER TO fiatless_schema_owner;

--
-- Name: append_withdrawal_lifecycle_event(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.append_withdrawal_lifecycle_event() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    lifecycle_event TEXT;
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status THEN
        RETURN NULL;
    END IF;

    lifecycle_event := 'withdrawal.' || NEW.status;
    -- Attempt exhaustion is its own terminal outcome, not an ordinary failure:
    -- nothing will retry, and the customer's money was never sent. Two spellings
    -- of the code exist in the tree (the reaper's and the EVM unsigned-claim
    -- recovery's); both mean the same thing to a merchant.
    IF NEW.status = 'failed' AND NEW.failure_code IN (
        'attempts_exhausted', 'withdrawal_attempts_exhausted'
    ) THEN
        lifecycle_event := 'withdrawal.attempts_exhausted';
    END IF;

    INSERT INTO public.outbox_events (
        id, project_id, deduplication_key, event_type, aggregate_type,
        aggregate_id, schema_version, payload, occurred_at, available_at,
        created_at
    ) VALUES (
        gen_random_uuid(),
        NEW.project_id,
        'withdrawal:' || NEW.id::text || ':' || lifecycle_event,
        lifecycle_event,
        'withdrawal',
        NEW.id::text,
        1,
        jsonb_strip_nulls(jsonb_build_object(
            'withdrawal_id', NEW.id::text,
            'network_id', NEW.blockchain_id::text,
            'status', NEW.status,
            'transaction_id', NEW.chain_transaction_id::text,
            'tx_hash', NEW.tx_hash,
            'failure_code', NEW.failure_code,
            'amounts', jsonb_build_array(jsonb_build_object(
                'chain_asset_id', NEW.chain_asset_id::text,
                'amount', NEW.raw_amount
            ))
        )),
        NEW.updated_at,
        NEW.updated_at,
        clock_timestamp()
    )
    ON CONFLICT (deduplication_key) DO NOTHING;

    RETURN NULL;
END;
$$;


ALTER FUNCTION public.append_withdrawal_lifecycle_event() OWNER TO fiatless_schema_owner;

--
-- Name: FUNCTION append_withdrawal_lifecycle_event(); Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON FUNCTION public.append_withdrawal_lifecycle_event() IS 'Appends one outbox event per withdrawal status transition, in the transaction that made it. Deferred so a lane that still writes its own event wins the deduplication key.';

--
-- Name: assert_bitcoin_reservation_release(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.assert_bitcoin_reservation_release() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    still_held INTEGER;
BEGIN
    IF NEW.status = 'active' THEN
        RETURN NEW;
    END IF;
    SELECT count(*) INTO still_held
      FROM public.bitcoin_utxos AS utxo
     WHERE utxo.reserved_by_reservation_id = NEW.id;
    IF still_held > 0 THEN
        RAISE EXCEPTION
            'a % bitcoin reservation still holds % coins',
            NEW.status, still_held
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.assert_bitcoin_reservation_release() OWNER TO fiatless_schema_owner;

--
-- Name: assert_bitcoin_reservation_totals(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.assert_bitcoin_reservation_totals() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    actual_count INTEGER;
    actual_amount BIGINT;
BEGIN
    IF NEW.status <> 'active' THEN
        RETURN NEW;
    END IF;
    SELECT count(*), COALESCE(sum(utxo.amount_sat), 0)
      INTO actual_count, actual_amount
      FROM public.bitcoin_utxos AS utxo
     WHERE utxo.reserved_by_reservation_id = NEW.id
       AND utxo.status = 'reserved';
    IF actual_count IS DISTINCT FROM NEW.input_count THEN
        RAISE EXCEPTION
            'bitcoin reservation claims % inputs but holds %',
            NEW.input_count, actual_count
            USING ERRCODE = '23514';
    END IF;
    -- The denormalised total is what a solvency check reads. If it could exceed
    -- the real sum, a withdrawal would be signed against coins that are not
    -- there; if it could fall short, change would be miscomputed and the
    -- difference paid to miners as fee.
    IF actual_amount IS DISTINCT FROM NEW.reserved_amount_sat THEN
        RAISE EXCEPTION
            'bitcoin reservation claims % sat but holds %',
            NEW.reserved_amount_sat, actual_amount
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.assert_bitcoin_reservation_totals() OWNER TO fiatless_schema_owner;

--
-- Name: assert_bitcoin_utxo_reservation_network(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.assert_bitcoin_utxo_reservation_network() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    reservation_network UUID;
    reservation_status TEXT;
BEGIN
    IF NEW.reserved_by_reservation_id IS NULL THEN
        RETURN NEW;
    END IF;
    SELECT reservation.blockchain_id, reservation.status
      INTO reservation_network, reservation_status
      FROM public.bitcoin_utxo_reservations AS reservation
     WHERE reservation.id = NEW.reserved_by_reservation_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'bitcoin UTXO references a reservation that does not exist'
            USING ERRCODE = '23503';
    END IF;
    -- A coin reserved by another network's reservation would be selected by a
    -- signer holding the wrong chain's keys.
    IF reservation_network IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'bitcoin UTXO and its reservation are on different networks'
            USING ERRCODE = '23514';
    END IF;
    -- Pointing at a terminal reservation would make the coin permanently
    -- unavailable: nothing releases a reservation that is already terminal.
    IF reservation_status <> 'active' THEN
        RAISE EXCEPTION 'bitcoin UTXO cannot be reserved by a % reservation',
            reservation_status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.assert_bitcoin_utxo_reservation_network() OWNER TO fiatless_schema_owner;

--
-- Name: assert_evm_sweep_broadcast_state_consistency(uuid); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.assert_evm_sweep_broadcast_state_consistency(checked_execution_id uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    execution_status TEXT;
    intent_id UUID;
    allocation_status TEXT;
    initial_attempt_status TEXT;
    case_id UUID;
    case_status TEXT;
    case_fence BIGINT;
    -- Named distinctly from evm_sweep_reconciliation_cases.resolution_code so
    -- plpgsql cannot resolve the SELECT list ambiguously (SQLSTATE 42702).
    case_resolution_code TEXT;
    has_unresolved_reorg_case BOOLEAN;
BEGIN
    IF checked_execution_id IS NULL THEN
        RAISE EXCEPTION 'EVM sweep broadcast consistency requires an execution'
            USING ERRCODE = '23503';
    END IF;

    SELECT status
      INTO execution_status
      FROM public.evm_sweep_leg_executions
     WHERE id = checked_execution_id;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    SELECT intent.id, allocation.status
      INTO intent_id, allocation_status
      FROM public.evm_sweep_signed_transaction_intents AS intent
      JOIN public.evm_sweep_nonce_allocations AS allocation
        ON allocation.id = intent.evm_sweep_nonce_allocation_id
       AND allocation.evm_sweep_leg_execution_id =
           intent.evm_sweep_leg_execution_id
       AND allocation.blockchain_id = intent.blockchain_id
     WHERE intent.evm_sweep_leg_execution_id = checked_execution_id
     ORDER BY intent.signing_generation DESC
     LIMIT 1;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    IF (
        SELECT count(*)
          FROM public.evm_sweep_signed_transaction_intents
         WHERE evm_sweep_leg_execution_id = checked_execution_id
    ) <> 1 THEN
        RAISE EXCEPTION 'EVM sweep v1 execution requires exactly one immutable signed intent'
            USING ERRCODE = '23514';
    END IF;

    SELECT status
      INTO initial_attempt_status
      FROM public.evm_sweep_broadcast_attempts
     WHERE signed_transaction_intent_id = intent_id
       AND reconciliation_case_id IS NULL;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'signed EVM sweep intent requires one initial durable broadcast attempt'
            USING ERRCODE = '23514';
    END IF;

    SELECT id, status, lease_fencing_token, resolution_code
      INTO case_id, case_status, case_fence, case_resolution_code
      FROM public.evm_sweep_reconciliation_cases
     WHERE signed_transaction_intent_id = intent_id;

    IF execution_status = 'signing' AND allocation_status = 'signed' THEN
        IF initial_attempt_status <> 'started' OR case_id IS NOT NULL THEN
            RAISE EXCEPTION 'prepared EVM sweep state requires one started initial attempt and no reconciliation'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'broadcast' AND
          allocation_status = 'broadcast' THEN
        IF case_id IS NULL THEN
            IF initial_attempt_status <> 'accepted' THEN
                RAISE EXCEPTION 'broadcast EVM sweep state requires its accepted initial attempt'
                    USING ERRCODE = '23514';
            END IF;
        ELSIF case_status <> 'resolved' OR
              initial_attempt_status NOT IN ('rejected','ambiguous') OR
              EXISTS (
                  SELECT 1
                    FROM public.evm_sweep_broadcast_attempts AS attempt
                   WHERE attempt.signed_transaction_intent_id = intent_id
                     AND attempt.status = 'started'
              ) OR (
                  case_resolution_code = 'rebroadcast_accepted' AND NOT EXISTS (
                      SELECT 1
                        FROM public.evm_sweep_broadcast_attempts AS attempt
                       WHERE attempt.reconciliation_case_id = case_id
                         AND attempt.status = 'accepted'
                  )
              ) OR (
                  case_resolution_code = 'observed_exact_transaction' AND EXISTS (
                      SELECT 1
                        FROM public.evm_sweep_broadcast_attempts AS attempt
                       WHERE attempt.reconciliation_case_id = case_id
                         AND attempt.status = 'accepted'
                  )
              ) THEN
            RAISE EXCEPTION 'resolved EVM sweep broadcast state does not match its exact attempt evidence'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status IN ('settled','reorg_pending') AND
          allocation_status = 'confirmed' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_transaction_links AS link
             WHERE link.evm_sweep_leg_execution_id = checked_execution_id
               AND link.signed_transaction_intent_id = intent_id
        ) THEN
            RAISE EXCEPTION 'settled EVM sweep execution requires its canonical transaction link'
                USING ERRCODE = '23514';
        END IF;
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'settled EVM sweep execution cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
        -- The transaction reached the chain either through an accepted send or
        -- through a reconciliation that observed the exact persisted bytes.
        IF NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'accepted'
        ) AND COALESCE(case_status, '') <> 'resolved' THEN
            RAISE EXCEPTION 'settled EVM sweep execution requires accepted or resolved send evidence'
                USING ERRCODE = '23514';
        END IF;
        -- Settlement and its reorg overlay are one fact, not two: a leg is
        -- settled only while no case disputes it, and reorg_pending only while
        -- one does.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_canonical_reorg_cases AS reorg
             WHERE reorg.evm_sweep_leg_execution_id = checked_execution_id
               AND reorg.status <> 'resolved'
        ) INTO has_unresolved_reorg_case;
        IF execution_status = 'reorg_pending' AND NOT has_unresolved_reorg_case THEN
            RAISE EXCEPTION 'reorg_pending EVM sweep execution requires an unresolved canonical reorg case'
                USING ERRCODE = '23514';
        END IF;
        IF execution_status = 'settled' AND has_unresolved_reorg_case THEN
            RAISE EXCEPTION 'settled EVM sweep execution cannot carry an unresolved canonical reorg case'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'reconciliation_required' AND
          allocation_status = 'reconciliation_required' THEN
        IF initial_attempt_status NOT IN ('rejected','ambiguous') OR
           case_id IS NULL OR
           case_status NOT IN (
               'pending','running','retry','operator_attention'
           ) OR EXISTS (
               SELECT 1
                 FROM public.evm_sweep_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id = intent_id
                  AND attempt.status = 'accepted'
           ) OR EXISTS (
               SELECT 1
                 FROM public.evm_sweep_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id = intent_id
                  AND attempt.status = 'started'
                  AND NOT (
                      case_status = 'running' AND
                      attempt.reconciliation_case_id = case_id AND
                      attempt.reconciliation_fencing_token = case_fence
                  )
           ) THEN
            RAISE EXCEPTION 'EVM sweep reconciliation state does not match its terminal/root and current-fence evidence'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'operator_attention' THEN
        -- Parking is the state whose whole purpose is that a human decides what
        -- happened, so the schema deliberately does not constrain why the
        -- allocation sits where it does. What must still hold is that nothing is
        -- in flight: a started attempt on a parked execution would be a send
        -- that no worker owns.
        --
        -- Before this branch existed, every terminal-park arm the leg guard
        -- allowed — from signing, broadcast, reconciliation_required, and now
        -- reorg_pending — was unreachable for any execution that had reached a
        -- signed intent, because such a pairing fell through to the split-state
        -- exception below.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'EVM sweep execution parked for an operator cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'expired_unsent' AND
          allocation_status = 'expired_unsent' THEN
        -- The leg guard already proved the expiration passed with the bytes
        -- off-chain. What this barrier adds is that the evidence trail is
        -- consistent at commit: nothing in flight, and no settlement claim.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'an expired-unsent sweep execution cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_transaction_links AS link
             WHERE link.evm_sweep_leg_execution_id = checked_execution_id
        ) THEN
            RAISE EXCEPTION 'an expired-unsent sweep execution cannot carry a canonical transaction link'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'EVM sweep execution, nonce allocation, attempt, and reconciliation states are split'
            USING ERRCODE = '23514';
    END IF;
END;
$$;


ALTER FUNCTION public.assert_evm_sweep_broadcast_state_consistency(checked_execution_id uuid) OWNER TO fiatless_schema_owner;

--
-- Name: assert_evm_sweep_execution_parent_consistency(uuid); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.assert_evm_sweep_execution_parent_consistency(checked_session_id uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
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
                   -- Two legs share one hold, so the first to settle leaves it
                   -- active: it is still paying for the second. Which of the
                   -- two states is correct is decided below, by counting the
                   -- fees actually charged against it — and the item follows
                   -- the hold, reserved while it is active and settled once it
                   -- is consumed.
                   execution.status IN ('settled','reorg_pending') AND NOT (
                       session.status = 'planned' AND (
                           (
                               item.status IN ('reserved','settled') AND
                               reservation.status IN ('active','consumed')
                           ) OR (
                               -- MIGRATION 81. A SIBLING leg on this hold
                               -- expired unsent, which ends the plan: the item
                               -- leaves the lane skipped and the hold goes back
                               -- to the project. This leg is not being rewritten
                               -- and its spend is not being forgotten -- the fee
                               -- it charged is an immutable
                               -- evm_sweep_fee_settlements row, and the money
                               -- itself is a network_fee posting canonical
                               -- ingestion wrote against the same transaction.
                               -- The reservation released around them is a
                               -- MAXIMUM that was never reached, not the fee.
                               --
                               -- Without this arm the two-leg TRC-20 flow had no
                               -- ending at all: a settled gas top-up whose token
                               -- leg expired unsent could not have its hold
                               -- released, so migration 61 refused to complete
                               -- the session, so no second session could open
                               -- for that asset, so the asset stopped being
                               -- swept -- for every other wallet too, on one
                               -- wedged item.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code =
                                   'expired_without_inclusion' AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'expired_unsent'
                               )
                           ) OR (
                               -- MIGRATION 112. The same ending as migration 81's
                               -- arm above, reached the only way EVM can reach it:
                               -- a SIBLING leg on this hold exhausted its
                               -- preparation attempts and was escalated. EVM
                               -- cannot use the expired_unsent arm at all, because
                               -- an EVM transaction has no expiration to prove
                               -- non-inclusion from.
                               --
                               -- This settled leg is not rewritten and its spend is
                               -- not forgotten: its fee is an immutable
                               -- evm_sweep_fee_settlements row and the money is a
                               -- network_fee posting. The reservation released
                               -- around them is a MAXIMUM never reached.
                               item.status = 'skipped' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'preparation_attempts_exhausted' AND
                               EXISTS (
                                   SELECT 1
                                     FROM public.evm_sweep_leg_executions AS sibling
                                    WHERE sibling.fee_reservation_id =
                                              execution.fee_reservation_id
                                      AND sibling.id <> execution.id
                                      AND sibling.status = 'operator_attention'
                                      AND sibling.attention_reason_code = 'preparation_attempts_exhausted'
                               )
                           )
                       )
                   )
               ) OR (
                   -- A parked execution keeps whichever hold state it held when
                   -- it parked: consumed if it had already settled, active if it
                   -- never got that far. Which one is not the schema's business
                   -- once a human owns the row, but it must still be one of them.
                   execution.status = 'operator_attention' AND NOT (
                       session.status = 'planned' AND (
                           (
                               item.status IN ('reserved','settled') AND
                               reservation.status IN ('active','consumed')
                           ) OR (
                               -- MIGRATION 112's exit. An execution escalated
                               -- because its preparation attempts ran out has given
                               -- its hold back and skipped its item, the same shape
                               -- the expired_unsent arm takes. Narrowed to that
                               -- exact attention code, and all three codes must
                               -- agree, so no other operator_attention case is
                               -- relaxed by this.
                               execution.attention_reason_code = 'preparation_attempts_exhausted' AND
                               item.status = 'skipped' AND
                               item.skip_reason_code = 'preparation_attempts_exhausted' AND
                               reservation.status = 'released' AND
                               reservation.release_reason_code = 'preparation_attempts_exhausted'
                           )
                       )
                   )
               ) OR (
                   -- An expiration that passed with the bytes off-chain
                   -- means the fee was never spent, so the hold must go
                   -- back to the project. The item leaves the active lane
                   -- as skipped: a later session re-observes the balance
                   -- and plans afresh, which is why this is not a retry of
                   -- the same plan at a second signing generation.
                   execution.status = 'expired_unsent' AND NOT (
                       session.status = 'planned' AND
                       item.status = 'skipped' AND
                       reservation.status = 'released' AND
                       reservation.release_reason_code = 'expired_without_inclusion'
                   )
               ) OR (
                   execution.status NOT IN (
                       'cancelled','settled','reorg_pending','operator_attention',
                       'expired_unsent'
                   ) AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'active'
                   )
               ) OR (
                   -- `nonce IS NOT NULL` rather than mere existence: a
                   -- Tron allocation exists to hold the address lane and
                   -- burns no replay slot, so a leg that failed before it
                   -- ever signed is not evidence of a spendable nonce.
                   execution.status = 'failed' AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                          AND allocation.nonce IS NOT NULL
                   )
               ) OR (
                   -- A nonce-bearing execution must never lose its hold. The
                   -- accepted set is active-or-consumed rather than active alone
                   -- so a settled leg that later parked still satisfies it; the
                   -- arms above already pin the exact hold for every status that
                   -- is not parked.
                   execution.status NOT IN (
                       'settled','reorg_pending','expired_unsent'
                   ) AND
                   (session.status <> 'planned' OR
                    item.status NOT IN ('reserved','settled') OR
                    reservation.status NOT IN ('active','consumed')) AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                          AND allocation.nonce IS NOT NULL
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep execution, parent, and fee-hold lifecycle must change atomically before signing'
            USING ERRCODE = '23514';
    END IF;

    -- A hold is consumed exactly when every leg its plan called for has charged
    -- its fee. Both directions matter: consuming early would release money the
    -- remaining leg still has to spend, and leaving it active once every leg
    -- has paid would hold the project's balance down forever.
    --
    -- The count is over fee settlements, not over legs currently in 'settled'.
    -- A settlement record is immutable evidence that money actually left; a
    -- leg's status is not, because a reorg moves a settled leg back out. Keying
    -- on the mutable one would demand that a consumed hold un-consume itself,
    -- which terminal-immutability forbids and which would be wrong anyway —
    -- the fee was really paid.
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.session_id = checked_session_id
           AND reservation.status IN ('active','consumed')
           AND (
               reservation.status = 'consumed'
           ) IS DISTINCT FROM (
               (
                   SELECT count(*)
                     FROM public.evm_sweep_fee_settlements AS settlement
                    WHERE settlement.fee_reservation_id = reservation.id
               ) = (
                   CASE
                       WHEN reservation.native_plan_id IS NOT NULL THEN 1
                       ELSE (
                           SELECT count(*)
                             FROM public.evm_sweep_erc20_plan_legs AS leg
                            WHERE leg.erc20_plan_id = reservation.erc20_plan_id
                              AND leg.blockchain_id = reservation.blockchain_id
                       )
                   END
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee hold is consumed exactly when every planned leg has charged its fee'
            USING ERRCODE = '23514';
    END IF;
END;
$$;


ALTER FUNCTION public.assert_evm_sweep_execution_parent_consistency(checked_session_id uuid) OWNER TO fiatless_schema_owner;

--
-- Name: assert_evm_sweep_reservation_consistency(uuid); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.assert_evm_sweep_reservation_consistency(checked_session_id uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    session_status TEXT;
    session_cancelled_by TEXT;
    session_cancelled_at TIMESTAMPTZ;
BEGIN
    SELECT session.status, session.cancelled_by, session.cancelled_at
      INTO session_status, session_cancelled_by, session_cancelled_at
      FROM public.evm_sweep_sessions AS session
     WHERE session.id = checked_session_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep reservation session is missing'
            USING ERRCODE = '23503';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_items AS item
         WHERE item.session_id = checked_session_id
           AND (item.status IN ('reserved','settled')) IS DISTINCT FROM EXISTS (
               SELECT 1
                 FROM public.evm_sweep_fee_reservations AS reservation
                WHERE reservation.evm_sweep_item_id = item.id
                  AND reservation.status IN ('active','consumed')
           )
    ) THEN
        RAISE EXCEPTION 'reserved EVM sweep item and active fee hold must exist together'
            USING ERRCODE = '23514';
    END IF;

    IF session_status = 'cancelled' AND (
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_items AS item
             WHERE item.session_id = checked_session_id
               AND item.status NOT IN ('skipped','cancelled')
        ) OR EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
              JOIN public.evm_sweep_items AS item
                ON item.id = reservation.evm_sweep_item_id
             WHERE item.session_id = checked_session_id
               AND reservation.status = 'active'
        )
    ) THEN
        RAISE EXCEPTION 'cancelled EVM sweep session must release holds and terminalize items atomically'
            USING ERRCODE = '23514';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.session_id = checked_session_id
           AND (
               (reservation.status = 'active' AND (
                    item.status <> 'reserved' OR session_status <> 'planned'
               )) OR
               -- A consumed hold means every planned leg charged its fee, which
               -- is the end of this item's sweep. The session stays 'planned'
               -- forever (that is its planning OUTCOME, not a lifecycle stage —
               -- see migration 61), so only the item moves.
               (reservation.status = 'consumed' AND (
                    item.status <> 'settled' OR session_status <> 'planned'
               )) OR
               (reservation.status = 'released' AND
                reservation.release_reason_code = 'session_cancelled' AND (
                    item.status <> 'cancelled' OR session_status <> 'cancelled' OR
                    reservation.released_by IS DISTINCT FROM session_cancelled_by OR
                    reservation.terminal_at > session_cancelled_at
               )) OR
               -- A hold released because the signed bytes expired unsent
               -- belongs to a session that is still planned and to an item
               -- that left the lane. It has no cancellation to agree with,
               -- so it is checked against its own evidence instead.
               (reservation.status = 'released' AND
                reservation.release_reason_code = 'expired_without_inclusion' AND (
                    item.status <> 'skipped' OR session_status <> 'planned' OR NOT EXISTS (
                        SELECT 1
                          FROM public.evm_sweep_leg_executions AS execution
                         WHERE execution.fee_reservation_id = reservation.id
                           AND execution.status = 'expired_unsent'
                    )
               ))
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee hold lifecycle conflicts with item/session evidence'
            USING ERRCODE = '23514';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.session_id = checked_session_id
           AND NOT (
               (
                   reservation.native_plan_id IS NOT NULL AND
                   reservation.erc20_plan_id IS NULL AND
                   EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_native_plans AS plan
                         JOIN public.chain_assets AS asset
                           ON asset.id = plan.chain_asset_id
                          AND asset.blockchain_id = plan.blockchain_id
                        WHERE plan.id = reservation.native_plan_id
                          AND plan.evm_sweep_item_id = reservation.evm_sweep_item_id
                          AND plan.blockchain_id = reservation.blockchain_id
                          AND plan.chain_asset_id = reservation.native_chain_asset_id
                          AND plan.plan_generation = reservation.plan_generation
                          AND plan.outcome = 'native_transfer'
                          AND asset.standard = 'native'
                          AND asset.amount_model = 'atomic_integer'
                          AND reservation.amount *
                              power(10::numeric, asset.decimals) =
                              plan.maximum_fee_atomic
                          AND NOT EXISTS (
                              SELECT 1
                                FROM public.evm_sweep_native_plans AS newer
                               WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                                 AND newer.plan_generation > plan.plan_generation
                          )
                   )
               ) OR (
                   reservation.native_plan_id IS NULL AND
                   reservation.erc20_plan_id IS NOT NULL AND
                   EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_erc20_plans AS plan
                         JOIN public.chain_assets AS asset
                           ON asset.id = plan.native_chain_asset_id
                          AND asset.blockchain_id = plan.blockchain_id
                        WHERE plan.id = reservation.erc20_plan_id
                          AND plan.evm_sweep_item_id = reservation.evm_sweep_item_id
                          AND plan.blockchain_id = reservation.blockchain_id
                          AND plan.native_chain_asset_id = reservation.native_chain_asset_id
                          AND plan.plan_generation = reservation.plan_generation
                          AND plan.outcome = 'token_transfer'
                          AND asset.standard = 'native'
                          AND asset.amount_model = 'atomic_integer'
                          AND reservation.amount *
                              power(10::numeric, asset.decimals) =
                              plan.aggregate_maximum_fee_atomic
                          AND NOT EXISTS (
                              SELECT 1
                                FROM public.evm_sweep_erc20_plans AS newer
                               WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                                 AND newer.plan_generation > plan.plan_generation
                          )
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee reservation provenance conflicts with its plan'
            USING ERRCODE = '23514';
    END IF;
END;
$$;


ALTER FUNCTION public.assert_evm_sweep_reservation_consistency(checked_session_id uuid) OWNER TO fiatless_schema_owner;

--
-- Name: assert_sweep_chain_identity_pairing(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.assert_sweep_chain_identity_pairing() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    chain_namespace TEXT;
BEGIN
    SELECT runtime.namespace INTO chain_namespace
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'sweep row references a network with no runtime identity'
            USING ERRCODE = '23503';
    END IF;
    IF chain_namespace = 'eip155' THEN
        IF NEW.eip155_chain_id IS NULL THEN
            RAISE EXCEPTION 'an eip155 sweep row must carry its EIP-155 chain id'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.eip155_chain_id IS NOT NULL THEN
        RAISE EXCEPTION 'a % sweep row must not carry an EIP-155 chain id', chain_namespace
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.assert_sweep_chain_identity_pairing() OWNER TO fiatless_schema_owner;

--
-- Name: assign_chain_transaction_canonicality_generation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.assign_chain_transaction_canonicality_generation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.canonicality_generation <> 0 THEN
            RAISE EXCEPTION 'new chain transaction canonicality generation must start at zero'
                USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;

    IF NEW.canonicality_generation IS DISTINCT FROM OLD.canonicality_generation THEN
        RAISE EXCEPTION 'chain transaction canonicality generation is database-owned'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.state IS DISTINCT FROM OLD.state AND NEW.state IN ('confirmed', 'reverted') THEN
        IF OLD.canonicality_generation = 9223372036854775807 THEN
            RAISE EXCEPTION 'chain transaction canonicality generation exhausted'
                USING ERRCODE = '22003';
        END IF;
        NEW.canonicality_generation := OLD.canonicality_generation + 1;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.assign_chain_transaction_canonicality_generation() OWNER TO fiatless_schema_owner;

--
-- Name: check_evm_sweep_broadcast_state_consistency(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.check_evm_sweep_broadcast_state_consistency() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    checked_execution_id UUID;
BEGIN
    IF TG_TABLE_NAME = 'evm_sweep_leg_executions' THEN
        checked_execution_id := NEW.id;
    ELSIF TG_TABLE_NAME IN (
        'evm_sweep_nonce_allocations',
        'evm_sweep_signed_transaction_intents',
        'evm_sweep_broadcast_attempts',
        'evm_sweep_reconciliation_cases'
    ) THEN
        checked_execution_id := NEW.evm_sweep_leg_execution_id;
    ELSE
        RAISE EXCEPTION 'unsupported EVM sweep broadcast consistency relation'
            USING ERRCODE = '55000';
    END IF;
    PERFORM public.assert_evm_sweep_broadcast_state_consistency(
        checked_execution_id
    );
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.check_evm_sweep_broadcast_state_consistency() OWNER TO fiatless_schema_owner;

--
-- Name: check_evm_sweep_execution_parent_consistency(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.check_evm_sweep_execution_parent_consistency() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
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


ALTER FUNCTION public.check_evm_sweep_execution_parent_consistency() OWNER TO fiatless_schema_owner;

--
-- Name: check_evm_sweep_reservation_consistency(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.check_evm_sweep_reservation_consistency() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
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
    ELSIF TG_TABLE_NAME = 'evm_sweep_erc20_plan_legs' THEN
        SELECT item.session_id
          INTO checked_session_id
          FROM public.evm_sweep_erc20_plans AS plan
          JOIN public.evm_sweep_items AS item
            ON item.id = plan.evm_sweep_item_id
         WHERE plan.id = NEW.erc20_plan_id;
    ELSE
        SELECT item.session_id
          INTO checked_session_id
          FROM public.evm_sweep_items AS item
         WHERE item.id = NEW.evm_sweep_item_id;
    END IF;
    PERFORM public.assert_evm_sweep_reservation_consistency(checked_session_id);
    IF TG_TABLE_NAME = 'evm_sweep_erc20_plan_legs' THEN
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
             WHERE reservation.erc20_plan_id = NEW.erc20_plan_id
        ) THEN
            RAISE EXCEPTION 'EVM sweep ERC-20 plan legs are frozen once fee reservation evidence exists'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.check_evm_sweep_reservation_consistency() OWNER TO fiatless_schema_owner;

--
-- Name: enforce_console_audit_namespace(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.enforce_console_audit_namespace() RETURNS trigger
    LANGUAGE plpgsql
    AS $_$
BEGIN
    -- Every other writer — the runtime, the CLI, a worker — is untouched. This
    -- constrains one identity, the one that gained INSERT below.
    IF current_user <> 'fiatless_admin' THEN
        RETURN NEW;
    END IF;

    IF NEW.actor_type <> 'admin_user' THEN
        RAISE EXCEPTION 'the console may only record admin_user actions, not %', NEW.actor_type
            USING ERRCODE = '42501';
    END IF;
    IF NEW.action !~ '^admin_console\.[a-z0-9_]+(\.[a-z0-9_]+)*$' THEN
        RAISE EXCEPTION 'the console may only record admin_console.* actions, not %', NEW.action
            USING ERRCODE = '42501';
    END IF;

    -- Read from the database, never from the admin container. The trail is
    -- ordered against rows written by other processes, and a skewed clock in
    -- one of them would interleave an incident's evidence wrongly.
    NEW.occurred_at := clock_timestamp();
    NEW.created_at := clock_timestamp();
    RETURN NEW;
END;
$_$;


ALTER FUNCTION public.enforce_console_audit_namespace() OWNER TO fiatless_schema_owner;

--
-- Name: FUNCTION enforce_console_audit_namespace(); Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON FUNCTION public.enforce_console_audit_namespace() IS 'Confines fiatless_admin audit inserts to admin_user actors in the admin_console namespace, with database-stamped times.';

--
-- Name: enforce_healthy_canonical_checkpoint_for_reservation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $_$
DECLARE
    chain_code VARCHAR(100);
    required_revision BIGINT;
    canonical_network BOOLEAN;
    canonical_streams INTEGER;
    checkpoint_id UUID;
BEGIN
    SELECT chain.code, withdrawal.allowlist_revision
      INTO chain_code, required_revision
      FROM public.withdrawals AS withdrawal
      JOIN public.blockchains AS blockchain ON blockchain.id = withdrawal.blockchain_id
      JOIN public.chains AS chain ON chain.id = blockchain.chain_id
     WHERE withdrawal.id = NEW.withdrawal_id
       AND withdrawal.project_id = NEW.project_id
       AND withdrawal.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal reservation has no matching network identity'
            USING ERRCODE = '23503';
    END IF;

    -- An immutable runtime identity is the durable proof that a network is
    -- served by a canonical runtime. The two legacy EVM tests are retained so a
    -- network provisioned before runtime identities existed stays gated, and the
    -- checkpoint test keeps a network gated even if its identity row were ever
    -- absent.
    canonical_network :=
        chain_code IN ('ethereum', 'bsc') OR
        chain_code ~ '^evm-[1-9][0-9]*$' OR
        EXISTS (
            SELECT 1
              FROM public.chain_runtime_identities AS runtime
             WHERE runtime.blockchain_id = NEW.blockchain_id
        ) OR
        EXISTS (
            SELECT 1
              FROM public.chain_sync_checkpoints AS typed_checkpoint
             WHERE typed_checkpoint.blockchain_id = NEW.blockchain_id
               AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
        );

    IF canonical_network THEN
        -- Exactly one canonical live lane per network. Zero means the runtime
        -- has not provisioned; more than one means two lanes disagree about the
        -- same chain, and neither may admit a spend.
        SELECT count(*)
          INTO canonical_streams
          FROM public.chain_sync_checkpoints AS typed_checkpoint
         WHERE typed_checkpoint.blockchain_id = NEW.blockchain_id
           AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$';
        IF canonical_streams <> 1 THEN
            RAISE EXCEPTION
                'canonical checkpoint is unavailable for withdrawal reservation'
                USING ERRCODE = '55000';
        END IF;

        SELECT checkpoint.id
          INTO checkpoint_id
          FROM public.chain_sync_checkpoints AS checkpoint
         WHERE checkpoint.blockchain_id = NEW.blockchain_id
           AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
           AND checkpoint.allowlist_revision = required_revision
           AND checkpoint.version > 0
           AND checkpoint.next_position > 0
           AND checkpoint.last_block_id IS NOT NULL
           AND checkpoint.last_block_hash IS NOT NULL
           AND btrim(checkpoint.last_block_hash) <> ''
           AND checkpoint.node_heads_observed_at IS NOT NULL
           AND checkpoint.last_successful_scan_at IS NOT NULL
           AND checkpoint.scanner_stale IS FALSE
           AND checkpoint.scanner_lag = 0
           AND checkpoint.halted_at IS NULL
           AND checkpoint.halt_reason IS NULL
           AND checkpoint.last_error IS NULL
         FOR SHARE;
        IF NOT FOUND OR checkpoint_id IS NULL THEN
            RAISE EXCEPTION
                'canonical checkpoint is unavailable for withdrawal reservation'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    RETURN NEW;
END;
$_$;


ALTER FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation() OWNER TO fiatless_schema_owner;

--
-- Name: FUNCTION enforce_healthy_canonical_checkpoint_for_reservation(); Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation() IS 'Fail-closed money admission for every canonical chain. Missing, ambiguous, lagging, stale, halted, incomplete, errored, or wrong-revision canonical checkpoints reject new reservations. Clearing halted_at alone never reopens spending.';

--
-- Name: enforce_history_backfill_deposit_wallet_identity(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.enforce_history_backfill_deposit_wallet_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'INSERT' AND NEW.job_protocol <> 1 THEN
        RAISE EXCEPTION 'new history jobs must use canonical protocol 1'
            USING ERRCODE = '23514';
    END IF;
    IF TG_OP = 'UPDATE' AND (
        NEW.job_protocol IS DISTINCT FROM OLD.job_protocol OR
        NEW.deposit_wallet_id IS DISTINCT FROM OLD.deposit_wallet_id
    ) THEN
        RAISE EXCEPTION 'history job protocol and deposit ownership are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.job_protocol = 0 THEN
        RETURN NEW;
    END IF;
    IF NOT EXISTS (
        SELECT 1
        FROM deposit_wallets deposit
        WHERE deposit.id = NEW.deposit_wallet_id
          AND deposit.project_id = NEW.project_id
          AND deposit.blockchain_id = NEW.blockchain_id
          AND deposit.wallet_id = NEW.wallet_id
          AND deposit.status = 'active'
    ) THEN
        RAISE EXCEPTION 'history job deposit wallet is not the active attached legacy wallet'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.enforce_history_backfill_deposit_wallet_identity() OWNER TO fiatless_schema_owner;

--
-- Name: enforce_history_backfill_wallet_blockchain(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.enforce_history_backfill_wallet_blockchain() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
        FROM wallets w
        JOIN wallet_meta wm ON wm.id = w.meta_id
        WHERE w.id = NEW.wallet_id
          AND wm.blockchain_id = NEW.blockchain_id
    ) THEN
        RAISE EXCEPTION 'history backfill wallet % does not belong to blockchain %',
            NEW.wallet_id, NEW.blockchain_id
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.enforce_history_backfill_wallet_blockchain() OWNER TO fiatless_schema_owner;

--
-- Name: enforce_webhook_endpoint_quota(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.enforce_webhook_endpoint_quota() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    -- Kept in step with maxWebhookEndpointsPerProject in
    -- internal/repositories/webhook_endpoints.go, where it is only a log
    -- message. This value is the authority.
    quota CONSTANT INTEGER := 20;
    active_count BIGINT;
BEGIN
    IF NEW.status <> 'active' THEN
        RETURN NEW;
    END IF;
    PERFORM pg_advisory_xact_lock(
        hashtextextended('fiatless:webhook_endpoint_quota:' || NEW.project_id::text, 0)
    );
    SELECT count(*) INTO active_count
      FROM public.webhook_endpoints
     WHERE project_id = NEW.project_id
       AND status = 'active';
    IF active_count >= quota THEN
        RAISE EXCEPTION
            'project % already has % active webhook endpoints (quota %)',
            NEW.project_id, active_count, quota
            USING ERRCODE = '54000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.enforce_webhook_endpoint_quota() OWNER TO fiatless_schema_owner;

--
-- Name: FUNCTION enforce_webhook_endpoint_quota(); Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON FUNCTION public.enforce_webhook_endpoint_quota() IS 'Serializes the per-project active webhook endpoint quota with a transaction-scoped advisory lock. The lock key string is immutable.';

--
-- Name: enforce_xrpl_sweep_native_plan_reserve(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.enforce_xrpl_sweep_native_plan_reserve() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    network_namespace TEXT;
    reserve_account TEXT;
    required_drops BIGINT;
BEGIN
    SELECT runtime.namespace
      INTO network_namespace
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'an EVM sweep native plan requires a runtime identity for the network'
            USING ERRCODE = '23503';
    END IF;
    IF network_namespace <> 'xrpl' THEN
        RETURN NEW;
    END IF;

    -- An XRPL plan that quotes a fee must quote it in drops. Reaching here in
    -- another mode means the plan was priced by a planner that does not know
    -- this chain, and its maximum_fee is denominated in something the ledger
    -- will not charge.
    IF NEW.outcome = 'native_transfer' AND NEW.fee_mode <> 'xrpl_drops' THEN
        RAISE EXCEPTION 'an XRPL consolidation must be priced in drops, got fee mode %',
            NEW.fee_mode
            USING ERRCODE = '23514';
    END IF;

    SELECT reserve.account_address, reserve.reserve_drops
      INTO reserve_account, required_drops
      FROM public.xrpl_sweep_account_reserves AS reserve
     WHERE reserve.balance_observation_id = NEW.balance_observation_id
       AND reserve.evm_sweep_item_id = NEW.evm_sweep_item_id
       AND reserve.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION
            'an XRPL consolidation plan requires the account reserve its balance observation recorded'
            USING ERRCODE = '23503';
    END IF;
    IF reserve_account IS DISTINCT FROM NEW.source_address THEN
        RAISE EXCEPTION
            'an XRPL consolidation plan for % carries the reserve of %',
            NEW.source_address, reserve_account
            USING ERRCODE = '23514';
    END IF;
    IF NEW.retain_amount_atomic < required_drops THEN
        RAISE EXCEPTION
            'an XRPL consolidation may not move XRP below the account reserve: % owes % drops of reserve and the plan retains only %',
            NEW.source_address, required_drops, NEW.retain_amount_atomic
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.enforce_xrpl_sweep_native_plan_reserve() OWNER TO fiatless_schema_owner;

--
-- Name: guard_evm_outbound_nonce_family(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.guard_evm_outbound_nonce_family() RETURNS trigger
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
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


ALTER FUNCTION public.guard_evm_outbound_nonce_family() OWNER TO fiatless_schema_owner;

--
-- Name: lock_project_asset_posting_account(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.lock_project_asset_posting_account() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    account_status VARCHAR(16);
BEGIN
    SELECT status
      INTO account_status
      FROM project_asset_accounts
     WHERE id = NEW.project_asset_account_id
       AND project_id = NEW.project_id
       AND blockchain_id = NEW.blockchain_id
       AND chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'posting account identity does not match project/network/asset'
            USING ERRCODE = '23503';
    END IF;
    IF account_status = 'closed' THEN
        RAISE EXCEPTION 'closed project asset account cannot receive postings'
            USING ERRCODE = '23514';
    END IF;
    PERFORM validate_outbound_exact_asset_amount(
        NEW.chain_asset_id, NEW.blockchain_id, NEW.amount, NEW.raw_amount
    );
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.lock_project_asset_posting_account() OWNER TO fiatless_schema_owner;

--
-- Name: mirror_project_chain_transaction_compatibility(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.mirror_project_chain_transaction_compatibility() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO project_chain_transactions (
        project_id, chain_transaction_id, blockchain_id, source, created_at
    ) VALUES (
        NEW.project_id, NEW.chain_transaction_id, NEW.blockchain_id,
        NEW.role, NEW.created_at
    ) ON CONFLICT (project_id, chain_transaction_id) DO NOTHING;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.mirror_project_chain_transaction_compatibility() OWNER TO fiatless_schema_owner;

--
-- Name: mirror_project_chain_transaction_role(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.mirror_project_chain_transaction_role() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO project_chain_transaction_roles (
        project_id, chain_transaction_id, blockchain_id, role, created_at
    ) VALUES (
        NEW.project_id, NEW.chain_transaction_id, NEW.blockchain_id,
        NEW.source, NEW.created_at
    ) ON CONFLICT (project_id, chain_transaction_id, role) DO NOTHING;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.mirror_project_chain_transaction_role() OWNER TO fiatless_schema_owner;

--
-- Name: protect_api_key_identity(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_api_key_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.key_prefix IS DISTINCT FROM OLD.key_prefix OR
       NEW.key_hash IS DISTINCT FROM OLD.key_hash OR
       NEW.hash_algorithm IS DISTINCT FROM OLD.hash_algorithm OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'API key identity and key digest are immutable; rotate by creating a new key'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_api_key_identity() OWNER TO fiatless_schema_owner;

--
-- Name: protect_bitcoin_reservation_lifecycle(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_bitcoin_reservation_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.purpose IS DISTINCT FROM OLD.purpose OR
       NEW.created_by IS DISTINCT FROM OLD.created_by THEN
        RAISE EXCEPTION 'bitcoin reservation identity is immutable'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'active' AND NEW.status IN ('consumed', 'released')
    ) THEN
        RAISE EXCEPTION 'invalid bitcoin reservation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    -- The fencing token only ever increases, and only while active. A token that
    -- could go backwards would let a stale worker's write land after a newer
    -- worker took over the same reservation.
    IF NEW.lease_fencing_token < OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'bitcoin reservation fencing token must not decrease'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status <> 'active' AND
       NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'a terminal bitcoin reservation cannot take a new lease'
            USING ERRCODE = '23514';
    END IF;

    -- Totals are fixed once the coins are attached. Growing them later would let
    -- a reservation claim value it never held.
    IF OLD.status = 'active' AND NEW.status = 'active' AND (
        NEW.reserved_amount_sat IS DISTINCT FROM OLD.reserved_amount_sat OR
        NEW.input_count IS DISTINCT FROM OLD.input_count
    ) THEN
        RAISE EXCEPTION 'bitcoin reservation totals are fixed while it is active'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_bitcoin_reservation_lifecycle() OWNER TO fiatless_schema_owner;

--
-- Name: protect_bitcoin_sweep_broadcast_attempt(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_bitcoin_sweep_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.run_id IS DISTINCT FROM OLD.run_id OR
       NEW.sweep_intent_id IS DISTINCT FROM OLD.sweep_intent_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.attempt_token IS DISTINCT FROM OLD.attempt_token OR
       NEW.run_fencing_token IS DISTINCT FROM OLD.run_fencing_token OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.worker_id IS DISTINCT FROM OLD.worker_id OR
       NEW.started_at IS DISTINCT FROM OLD.started_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'started' AND NEW.status IN ('accepted', 'rejected', 'ambiguous')
    ) THEN
        RAISE EXCEPTION 'invalid Bitcoin sweep broadcast attempt status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_bitcoin_sweep_broadcast_attempt() OWNER TO fiatless_schema_owner;

--
-- Name: protect_bitcoin_utxo_cursor(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_bitcoin_utxo_cursor() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id THEN
        RAISE EXCEPTION 'bitcoin UTXO ingestion cursor identity is immutable'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.next_position < OLD.next_position THEN
        RAISE EXCEPTION
            'bitcoin UTXO ingestion cursor cannot move backwards, % -> %',
            OLD.next_position, NEW.next_position
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_bitcoin_utxo_cursor() OWNER TO fiatless_schema_owner;

--
-- Name: protect_bitcoin_utxo_lifecycle(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_bitcoin_utxo_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    -- The outpoint is the identity and is immutable. Rewriting it would move a
    -- reservation onto a different coin without any status changing.
    IF NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.txid IS DISTINCT FROM OLD.txid OR
       NEW.vout IS DISTINCT FROM OLD.vout OR
       NEW.amount_sat IS DISTINCT FROM OLD.amount_sat OR
       NEW.script_pubkey IS DISTINCT FROM OLD.script_pubkey OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.observed_block_id IS DISTINCT FROM OLD.observed_block_id OR
       NEW.chain_transaction_id IS DISTINCT FROM OLD.chain_transaction_id THEN
        RAISE EXCEPTION 'bitcoin UTXO identity and value are immutable'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'available' AND NEW.status = 'reserved') OR
        (OLD.status = 'reserved'  AND NEW.status = 'available') OR
        (OLD.status = 'reserved'  AND NEW.status = 'spent') OR
        -- A coin can be spent while merely available: another party may control
        -- a co-signed script, and canonical ingestion is the authority on what
        -- actually happened regardless of what we reserved.
        (OLD.status = 'available' AND NEW.status = 'spent')
    ) THEN
        RAISE EXCEPTION 'invalid bitcoin UTXO status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    -- Spent is terminal. A spent coin returning to available would be offered
    -- to a signer as fundable money that no longer exists.
    IF OLD.status = 'spent' AND NEW.status <> 'spent' THEN
        RAISE EXCEPTION 'a spent bitcoin UTXO cannot be un-spent'
            USING ERRCODE = '23514';
    END IF;

    -- Which reservation spent the coin is settled the moment it is spent.
    IF OLD.spent_by_reservation_id IS NOT NULL AND
       NEW.spent_by_reservation_id IS DISTINCT FROM OLD.spent_by_reservation_id THEN
        RAISE EXCEPTION 'the reservation a spent bitcoin UTXO was spent under is immutable'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_bitcoin_utxo_lifecycle() OWNER TO fiatless_schema_owner;

--
-- Name: protect_chain_event_observation_identity(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_chain_event_observation_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_event_id IS DISTINCT FROM OLD.chain_event_id OR
       NEW.source IS DISTINCT FROM OLD.source OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.observation_key IS DISTINCT FROM OLD.observation_key OR
       NEW.block_position IS DISTINCT FROM OLD.block_position OR
       NEW.block_hash IS DISTINCT FROM OLD.block_hash OR
       NEW.content_hash IS DISTINCT FROM OLD.content_hash OR
       NEW.first_observed_at IS DISTINCT FROM OLD.first_observed_at THEN
        RAISE EXCEPTION 'chain event observation identity/content is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_chain_event_observation_identity() OWNER TO fiatless_schema_owner;

--
-- Name: protect_chain_ingest_conflict_identity(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_chain_ingest_conflict_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.status <> 'open' THEN
        RAISE EXCEPTION 'resolved ingest conflicts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.event_key IS DISTINCT FROM OLD.event_key OR
       NEW.incumbent_source IS DISTINCT FROM OLD.incumbent_source OR
       NEW.observed_source IS DISTINCT FROM OLD.observed_source OR
       NEW.incumbent_content_hash IS DISTINCT FROM OLD.incumbent_content_hash OR
       NEW.observed_content_hash IS DISTINCT FROM OLD.observed_content_hash OR
       NEW.details IS DISTINCT FROM OLD.details OR
       NEW.detected_at IS DISTINCT FROM OLD.detected_at THEN
        RAISE EXCEPTION 'ingest conflict evidence is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_chain_ingest_conflict_identity() OWNER TO fiatless_schema_owner;

--
-- Name: protect_chain_transaction_receipt_outcome(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_chain_transaction_receipt_outcome() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.succeeded IS NOT NULL AND
       NEW.succeeded IS DISTINCT FROM OLD.succeeded THEN
        RAISE EXCEPTION 'known chain transaction receipt outcome is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_chain_transaction_receipt_outcome() OWNER TO fiatless_schema_owner;

--
-- Name: protect_deposit_wallet_identity(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_deposit_wallet_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.external_id IS DISTINCT FROM OLD.external_id OR
       NEW.requested_address_type IS DISTINCT FROM OLD.requested_address_type OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'deposit wallet command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.wallet_id IS NOT NULL AND (
       NEW.wallet_id IS DISTINCT FROM OLD.wallet_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.actual_address_type IS DISTINCT FROM OLD.actual_address_type OR
       NEW.routing_tag IS DISTINCT FROM OLD.routing_tag) THEN
        RAISE EXCEPTION 'allocated deposit wallet identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status = 'failed' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'failed deposit wallet command is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('allocating', 'failed')) OR
        (OLD.status = 'allocating' AND NEW.status IN ('queued', 'active', 'failed'))
    ) THEN
        RAISE EXCEPTION 'invalid deposit wallet status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_deposit_wallet_identity() OWNER TO fiatless_schema_owner;

--
-- Name: protect_evm_nonce_allocation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_evm_nonce_allocation() RETURNS trigger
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


ALTER FUNCTION public.protect_evm_nonce_allocation() OWNER TO fiatless_schema_owner;

--
-- Name: protect_evm_nonce_state(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_evm_nonce_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM nonce state cannot be deleted while allocations may exist'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM nonce state identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.next_nonce < OLD.next_nonce OR NEW.version <> OLD.version + 1 THEN
        RAISE EXCEPTION 'EVM nonce state updates require a monotonic nonce and exactly one new version'
            USING ERRCODE = '40001';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM nonce state observation time cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_nonce_state() OWNER TO fiatless_schema_owner;

--
-- Name: protect_evm_sweep_broadcast_attempt(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_evm_sweep_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    governing_status TEXT;
    governing_fence BIGINT;
    governing_owner TEXT;
    governing_lease_expires_at TIMESTAMPTZ;
    expected_hash TEXT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep broadcast attempts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.attempt_number IS DISTINCT FROM OLD.attempt_number OR
       NEW.attempt_token IS DISTINCT FROM OLD.attempt_token OR
       NEW.execution_fencing_token IS DISTINCT FROM OLD.execution_fencing_token OR
       NEW.reconciliation_case_id IS DISTINCT FROM OLD.reconciliation_case_id OR
       NEW.reconciliation_fencing_token IS DISTINCT FROM OLD.reconciliation_fencing_token OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.worker_id IS DISTINCT FROM OLD.worker_id OR
       NEW.started_at IS DISTINCT FROM OLD.started_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep broadcast attempt identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep broadcast attempt updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status <> 'started' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep broadcast attempts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'started' AND
        NEW.status IN ('accepted','rejected','ambiguous')
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep broadcast attempt status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF OLD.reconciliation_case_id IS NULL THEN
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO governing_status, governing_fence, governing_owner,
               governing_lease_expires_at
          FROM public.evm_sweep_leg_executions
         WHERE id = OLD.evm_sweep_leg_execution_id
           AND blockchain_id = OLD.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR governing_status <> 'signing' OR
           governing_fence IS DISTINCT FROM OLD.execution_fencing_token OR
           governing_owner IS DISTINCT FROM OLD.worker_id THEN
            RAISE EXCEPTION 'EVM sweep attempt no longer belongs to its fenced signing owner'
                USING ERRCODE = '40001';
        END IF;
    ELSE
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO governing_status, governing_fence, governing_owner,
               governing_lease_expires_at
          FROM public.evm_sweep_reconciliation_cases
         WHERE id = OLD.reconciliation_case_id
           AND signed_transaction_intent_id = OLD.signed_transaction_intent_id
           AND evm_sweep_leg_execution_id = OLD.evm_sweep_leg_execution_id
           AND blockchain_id = OLD.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR governing_status <> 'running' OR
           governing_fence IS DISTINCT FROM OLD.reconciliation_fencing_token OR
           governing_owner IS DISTINCT FROM OLD.worker_id THEN
            RAISE EXCEPTION 'EVM sweep attempt no longer belongs to its fenced reconciliation owner'
                USING ERRCODE = '40001';
        END IF;
    END IF;

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF NEW IS DISTINCT FROM OLD THEN
            RAISE EXCEPTION 'started EVM sweep attempt changes require a terminal result'
                USING ERRCODE = '55000';
        END IF;
        RETURN NEW;
    END IF;

    IF NEW.status = 'accepted' THEN
        IF governing_lease_expires_at IS NULL OR
           governing_lease_expires_at <= clock_timestamp() OR
           OLD.safe_context IS DISTINCT FROM
               '{"exact_persisted_bytes":true,"phase":"prepared_no_send"}'::jsonb OR
           NEW.safe_context IS DISTINCT FROM
               '{"exact_persisted_bytes":true,"network_send_attempted":true,"phase":"accepted"}'::jsonb THEN
            RAISE EXCEPTION 'accepted EVM sweep attempt requires its live fenced exact-byte callback'
                USING ERRCODE = '40001';
        END IF;
        SELECT tx_hash
          INTO expected_hash
          FROM public.evm_sweep_signed_transaction_intents
         WHERE id = OLD.signed_transaction_intent_id
           AND evm_sweep_leg_execution_id = OLD.evm_sweep_leg_execution_id
           AND blockchain_id = OLD.blockchain_id;
        IF NOT FOUND OR NEW.provider_reference IS DISTINCT FROM expected_hash THEN
            RAISE EXCEPTION 'accepted EVM sweep provider reference must equal the immutable transaction hash'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.status = 'rejected' THEN
        IF NEW.safe_context IS DISTINCT FROM
               '{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"rejected"}'::jsonb THEN
            RAISE EXCEPTION 'rejected EVM sweep attempt must prove no network send was attempted'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.status = 'ambiguous' THEN
        IF NEW.safe_context IS DISTINCT FROM
               '{"exact_persisted_bytes":true,"phase":"ambiguous","send_outcome":"unknown"}'::jsonb THEN
            RAISE EXCEPTION 'ambiguous EVM sweep attempt must preserve an unknown exact-byte send outcome'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_broadcast_attempt() OWNER TO fiatless_schema_owner;

--
-- Name: protect_evm_sweep_canonical_reorg_case(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_evm_sweep_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.chain_transaction_id IS DISTINCT FROM OLD.chain_transaction_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.transaction_link_id IS DISTINCT FROM OLD.transaction_link_id OR
       NEW.fee_reservation_id IS DISTINCT FROM OLD.fee_reservation_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.former_execution_status IS DISTINCT FROM OLD.former_execution_status OR
       NEW.former_transaction_state IS DISTINCT FROM OLD.former_transaction_state OR
       NEW.former_inclusion_block_id IS DISTINCT FROM OLD.former_inclusion_block_id OR
       NEW.former_inclusion_position IS DISTINCT FROM OLD.former_inclusion_position OR
       NEW.former_inclusion_block_hash IS DISTINCT FROM OLD.former_inclusion_block_hash OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.audit_event_id IS DISTINCT FROM OLD.audit_event_id OR
       NEW.detected_by IS DISTINCT FROM OLD.detected_by OR
       NEW.detected_at IS DISTINCT FROM OLD.detected_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case evidence is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'resolved' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'resolved EVM sweep canonical reorg cases are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    -- operator_attention is deliberately absorbing: only a human, through a
    -- separate reviewed change, ever moves a case out of it.
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'open' AND NEW.status IN ('reappeared', 'operator_attention')) OR
        (OLD.status = 'reappeared' AND NEW.status IN ('resolved', 'operator_attention'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep canonical reorg case transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_canonical_reorg_case() OWNER TO fiatless_schema_owner;

--
-- Name: protect_evm_sweep_fee_reservation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_evm_sweep_fee_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    locked_account UUID;
    settled_total NUMERIC;
    settled_count INTEGER;
    completing_count INTEGER;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep fee reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.native_chain_asset_id IS DISTINCT FROM OLD.native_chain_asset_id OR
       NEW.project_asset_account_id IS DISTINCT FROM OLD.project_asset_account_id OR
       NEW.native_plan_id IS DISTINCT FROM OLD.native_plan_id OR
       NEW.erc20_plan_id IS DISTINCT FROM OLD.erc20_plan_id OR
       NEW.plan_generation IS DISTINCT FROM OLD.plan_generation OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.reservation_token IS DISTINCT FROM OLD.reservation_token OR
       NEW.reserved_by IS DISTINCT FROM OLD.reserved_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep fee reservation identity and amount are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('released','consumed') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep fee reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'active EVM sweep fee reservations change only by release or settlement'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (
            OLD.status = 'active' AND NEW.status = 'released' AND
            NEW.release_reason_code IN (
                'session_cancelled','expired_without_inclusion',
                'preparation_attempts_exhausted'
            ) AND
            NEW.released_by IS NOT NULL AND btrim(NEW.released_by) <> '' AND
            NEW.terminal_at IS NOT NULL
        ) OR (
            OLD.status = 'active' AND NEW.status = 'consumed' AND
            NEW.settlement_posting_id IS NOT NULL AND
            NEW.terminal_at IS NOT NULL
        )
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep fee reservation transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status = 'consumed' THEN
        SELECT COALESCE(sum(settlement.amount), 0), count(*)
          INTO settled_total, settled_count
          FROM public.evm_sweep_fee_settlements AS settlement
         WHERE settlement.fee_reservation_id = NEW.id;
        -- The completing posting must be one of this hold's own fee
        -- settlements, so a hold can never be closed against a stranger.
        SELECT count(*) INTO completing_count
          FROM public.evm_sweep_fee_settlements AS settlement
         WHERE settlement.fee_reservation_id = NEW.id
           AND settlement.project_asset_posting_id = NEW.settlement_posting_id;
        IF settled_count = 0 OR completing_count <> 1 OR
           settled_total > NEW.amount THEN
            RAISE EXCEPTION 'consumed EVM sweep fee reservation requires its own fee settlements within the reserved maximum'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT account.id
      INTO locked_account
      FROM public.project_asset_accounts AS account
     WHERE account.id = OLD.project_asset_account_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep fee reservation account disappeared'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_fee_reservation() OWNER TO fiatless_schema_owner;

--
-- Name: protect_evm_sweep_fee_settlement(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_evm_sweep_fee_settlement() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    posting_direction TEXT;
    posting_account UUID;
    posting_asset UUID;
    posting_role TEXT;
    posting_amount NUMERIC;
    hold_account UUID;
    hold_asset UUID;
    hold_amount NUMERIC;
    hold_status TEXT;
    settled_total NUMERIC;
    execution_status TEXT;
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        RAISE EXCEPTION 'EVM sweep fee settlements are immutable'
            USING ERRCODE = '55000';
    END IF;

    SELECT reservation.project_asset_account_id, reservation.native_chain_asset_id,
           reservation.amount, reservation.status
      INTO hold_account, hold_asset, hold_amount, hold_status
      FROM public.evm_sweep_fee_reservations AS reservation
     WHERE reservation.id = NEW.fee_reservation_id
       AND reservation.project_id = NEW.project_id
       AND reservation.blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep fee settlement references no fee reservation'
            USING ERRCODE = '23503';
    END IF;
    -- A hold that has already gone terminal cannot acquire another leg's fee.
    IF hold_status <> 'active' THEN
        RAISE EXCEPTION 'EVM sweep fee settlement requires an active fee reservation'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.status INTO execution_status
      FROM public.evm_sweep_leg_executions AS execution
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.fee_reservation_id = NEW.fee_reservation_id;
    IF NOT FOUND OR execution_status NOT IN ('broadcast','settled') THEN
        RAISE EXCEPTION 'EVM sweep fee settlement requires a broadcast leg of its own hold'
            USING ERRCODE = '23514';
    END IF;

    SELECT posting.direction, posting.project_asset_account_id,
           posting.chain_asset_id, posting.role, posting.amount
      INTO posting_direction, posting_account, posting_asset,
           posting_role, posting_amount
      FROM public.project_asset_postings AS posting
     WHERE posting.id = NEW.project_asset_posting_id;
    IF NOT FOUND OR
       posting_direction <> 'debit' OR
       posting_role <> 'network_fee' OR
       posting_account IS DISTINCT FROM hold_account OR
       posting_asset IS DISTINCT FROM hold_asset OR
       posting_amount IS DISTINCT FROM NEW.amount THEN
        RAISE EXCEPTION 'EVM sweep fee settlement requires the exact native-fee debit on its hold account'
            USING ERRCODE = '23514';
    END IF;

    -- The aggregate ceiling. Each leg alone may be well within the hold while
    -- the pair exceeds it, and that is precisely the overspend to refuse.
    SELECT COALESCE(sum(settlement.amount), 0) INTO settled_total
      FROM public.evm_sweep_fee_settlements AS settlement
     WHERE settlement.fee_reservation_id = NEW.fee_reservation_id;
    IF settled_total + NEW.amount > hold_amount THEN
        RAISE EXCEPTION 'EVM sweep fee settlements exceed their reserved maximum'
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_fee_settlement() OWNER TO fiatless_schema_owner;

--
-- Name: protect_evm_sweep_item_pre_sign_lifecycle(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    has_expired_unsent_execution BOOLEAN;
    has_exhausted_preparation BOOLEAN;
    has_consumed_fee_hold BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep items cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.deposit_wallet_id IS DISTINCT FROM OLD.deposit_wallet_id OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.derivation_path IS DISTINCT FROM OLD.derivation_path OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep item identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    -- 'settled' joins the terminal set. A finished sweep is spent evidence: a
    -- later session may already have enrolled this address for this asset, so
    -- reopening the row would put two live items on one lane behind the back of
    -- uq_evm_sweep_items_active_lane.
    IF OLD.status IN ('settled','skipped','cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep items are immutable'
            USING ERRCODE = '55000';
    END IF;

    -- The proofs for the two skip arms, read once and only when needed.
    has_expired_unsent_execution := FALSE;
    has_exhausted_preparation := FALSE;
    IF OLD.status = 'reserved' AND NEW.status = 'skipped' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'expired_unsent'
        ) INTO has_expired_unsent_execution;
        -- The second admitted proof, added by migration 112. An EVM execution can
        -- never expire unsent, because an EVM transaction carries no expiration to
        -- prove non-inclusion from, so before this arm existed a two-leg sweep
        -- whose token leg could never be prepared had NO exit at all: its hold
        -- stayed 'active' forever, and an active hold also keeps the address in
        -- active_evm_address_lanes, so the address became unsweepable for every
        -- asset.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.evm_sweep_item_id = NEW.id
               AND execution.session_id = NEW.session_id
               AND execution.blockchain_id = NEW.blockchain_id
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'preparation_attempts_exhausted'
        ) INTO has_exhausted_preparation;
        IF NOT has_expired_unsent_execution AND NOT has_exhausted_preparation THEN
            RAISE EXCEPTION
                'a reserved EVM sweep item may only be skipped once its execution expired unsent or exhausted its preparation attempts'
                USING ERRCODE = '55000';
        END IF;
        -- ck_evm_sweep_items_skip already demands a non-blank reason. Pinning the
        -- exact value is what stops this arm being reused for an unrelated skip:
        -- a released hold must always be traceable to the proof that justified it.
        IF has_expired_unsent_execution AND
           NEW.skip_reason_code IS DISTINCT FROM 'expired_unsent' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item requires the expired_unsent reason code'
                USING ERRCODE = '23514';
        END IF;
        -- The second arm pins its own code for the same reason. Accepting either
        -- code against either proof would let one arm launder the other's
        -- evidence, and the release_reason_code on the hold is chosen to match.
        IF NOT has_expired_unsent_execution AND has_exhausted_preparation AND
           NEW.skip_reason_code IS DISTINCT FROM 'preparation_attempts_exhausted' THEN
            RAISE EXCEPTION
                'skipping a reserved EVM sweep item on an exhausted preparation requires the preparation_attempts_exhausted reason code'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    -- The proof for the settled arm. A consumed hold is the database's own
    -- statement that every leg this item's plan called for has charged its fee,
    -- so it is exactly the evidence "the sweep finished" needs. Anything weaker
    -- would let a writer free the address lane while a second leg is still in
    -- flight, and the next session would plan the same address twice.
    has_consumed_fee_hold := FALSE;
    IF OLD.status = 'reserved' AND NEW.status = 'settled' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
             WHERE reservation.evm_sweep_item_id = NEW.id
               AND reservation.project_id = NEW.project_id
               AND reservation.blockchain_id = NEW.blockchain_id
               AND reservation.status = 'consumed'
        ) INTO has_consumed_fee_hold;
        IF NOT has_consumed_fee_hold THEN
            RAISE EXCEPTION
                'a reserved EVM sweep item may only settle once its fee hold is consumed'
                USING ERRCODE = '55000';
        END IF;
        IF NEW.skip_reason_code IS NOT NULL THEN
            RAISE EXCEPTION 'a settled EVM sweep item carries no skip reason'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('reserved','skipped','cancelled')) OR
        (OLD.status = 'reserved' AND NEW.status = 'cancelled') OR
        (OLD.status = 'reserved' AND NEW.status = 'skipped' AND
         (has_expired_unsent_execution OR has_exhausted_preparation)) OR
        (OLD.status = 'reserved' AND NEW.status = 'settled' AND
         has_consumed_fee_hold)
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep item status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle() OWNER TO fiatless_schema_owner;

--
-- Name: protect_evm_sweep_leg_execution(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_evm_sweep_leg_execution() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    has_nonce_allocation BOOLEAN;
    has_signed_intent BOOLEAN;
    expired_intent_id UUID;
    expired_intent_hash TEXT;
    intent_expiration TIMESTAMPTZ;
    allocated_nonce NUMERIC;
    has_open_reorg_case BOOLEAN;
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
    IF OLD.status IN (
           'failed','operator_attention','cancelled','expired_unsent'
       ) AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep leg executions are immutable'
            USING ERRCODE = '55000';
    END IF;
    -- `settled` stays terminal in every ordinary sense: the single exception is
    -- a canonical reorg that has already opened its own durable case, so a
    -- settled leg can never be re-opened by application code alone.
    IF OLD.status = 'settled' AND NEW.status IS NOT DISTINCT FROM OLD.status AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep leg executions are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'settled' AND NEW.status = 'reorg_pending' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_canonical_reorg_cases AS reorg
             WHERE reorg.evm_sweep_leg_execution_id = OLD.id
               AND reorg.status = 'open'
        ) INTO has_open_reorg_case;
        IF NOT has_open_reorg_case THEN
            RAISE EXCEPTION 'a settled EVM sweep leg can only move to reorg_pending under an open reorg case'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    IF OLD.status = 'reorg_pending' AND NEW.status = 'settled' AND NOT EXISTS (
        SELECT 1
          FROM public.evm_sweep_canonical_reorg_cases AS reorg
         WHERE reorg.evm_sweep_leg_execution_id = OLD.id
           AND reorg.status = 'reappeared'
    ) THEN
        RAISE EXCEPTION 'a reorg_pending EVM sweep leg can only re-settle once its transaction reappeared'
            USING ERRCODE = '55000';
    END IF;
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_sweep_nonce_allocations AS allocation
         WHERE allocation.evm_sweep_leg_execution_id = OLD.id
           AND allocation.nonce IS NOT NULL
    ) INTO has_nonce_allocation;
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_sweep_signed_transaction_intents AS intent
         WHERE intent.evm_sweep_leg_execution_id = OLD.id
    ) INTO has_signed_intent;
    IF (has_nonce_allocation OR has_signed_intent) AND
       OLD.status = 'signing' AND (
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
        RAISE EXCEPTION 'committed sweep execution cannot be reclaimed, failed, or cancelled'
            USING ERRCODE = '55000';
    END IF;
    -- ── The no-send proof ──────────────────────────────────────────────
    --
    -- expired_unsent is the only terminal a committed execution may reach, and
    -- it exists for exactly one reason: on a protocol whose signed bytes carry
    -- an expiration, the passing of that expiration without inclusion is a
    -- DEFINITIVE proof that those bytes can never be included. EVM has no such
    -- field -- a signed EVM transaction is valid forever -- so an EVM leg must
    -- never reach here, and the nonce test below is what stops it. Removing
    -- that test would let an EVM leg release its fee hold and re-plan while the
    -- original signed transaction is still minable, which is a double spend.
    IF NEW.status = 'expired_unsent' AND OLD.status <> 'expired_unsent' THEN
        -- ORDER BY generation DESC LIMIT 1, not an unordered read.
        --
        -- uq_evm_sweep_nonce_allocations_execution_generation permits ONE
        -- allocation per generation, so a leg that was reclaimed carries more
        -- than one. Without an ordering this proof would test the nonce-is-NULL
        -- and intent-exists facts against whichever row the scan happened to
        -- return -- possibly a terminalised earlier allocation -- while the live
        -- one told a different story. assert_evm_sweep_broadcast_state_consistency
        -- already orders its equivalent lookup; this did not.
        SELECT allocation.nonce, intent.id
          INTO allocated_nonce, expired_intent_id
          FROM public.evm_sweep_nonce_allocations AS allocation
          LEFT JOIN public.evm_sweep_signed_transaction_intents AS intent
            ON intent.evm_sweep_nonce_allocation_id = allocation.id
         WHERE allocation.evm_sweep_leg_execution_id = OLD.id
         ORDER BY allocation.generation DESC
         LIMIT 1;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'an EVM sweep execution with no allocation cannot expire unsent'
                USING ERRCODE = '23514';
        END IF;
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'a nonce-bearing sweep execution has no expiration and cannot expire unsent'
                USING ERRCODE = '55000';
        END IF;
        IF expired_intent_id IS NULL THEN
            RAISE EXCEPTION 'an unsigned sweep execution cannot expire unsent'
                USING ERRCODE = '23514';
        END IF;
        SELECT sidecar.expiration, sidecar.transaction_hash
          INTO intent_expiration, expired_intent_hash
          FROM public.tron_sweep_transaction_intents AS sidecar
         WHERE sidecar.signed_transaction_intent_id = expired_intent_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'expiring a sweep intent unsent requires its protocol expiration record'
                USING ERRCODE = '23503';
        END IF;
        IF intent_expiration > clock_timestamp() THEN
            RAISE EXCEPTION 'a sweep intent that has not expired cannot be terminalized unsent'
                USING ERRCODE = '55000';
        END IF;
        -- A started attempt is a send this transaction does not own the
        -- outcome of. Terminalizing under it would race the worker that is
        -- still inside its RPC call.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = expired_intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'a sweep intent with a started broadcast attempt cannot expire unsent'
                USING ERRCODE = '40001';
        END IF;
        -- And the chain must not already hold it. Expiration proves it cannot
        -- be included FROM NOW ON; it says nothing about a block that already
        -- included it before the deadline.
        IF EXISTS (
            SELECT 1
              FROM public.chain_transactions AS chain_transaction
             WHERE chain_transaction.blockchain_id = OLD.blockchain_id
               AND chain_transaction.tx_hash = expired_intent_hash
               AND chain_transaction.state <> 'reverted'
        ) THEN
            RAISE EXCEPTION 'a sweep intent already on the chain cannot expire unsent'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND
         NEW.status IN ('signing','failed','cancelled')) OR
        (OLD.status = 'signing' AND
         NEW.status IN (
             'broadcast','reconciliation_required','failed',
             'operator_attention','cancelled','expired_unsent'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN (
             'settled','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN ('broadcast','operator_attention','expired_unsent')) OR
        (OLD.status = 'settled' AND NEW.status = 'reorg_pending') OR
        (OLD.status = 'reorg_pending' AND
         NEW.status IN ('settled','operator_attention'))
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
            ELSIF NOT has_nonce_allocation AND NOT has_signed_intent AND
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


ALTER FUNCTION public.protect_evm_sweep_leg_execution() OWNER TO fiatless_schema_owner;

--
-- Name: protect_evm_sweep_nonce_allocation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_evm_sweep_nonce_allocation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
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
    IF OLD.status IN (
           'confirmed','replaced','operator_attention','expired_unsent'
       ) AND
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
         NEW.status IN (
             'broadcast','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN (
             'confirmed','replaced','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN (
             'signed','broadcast','confirmed','replaced','operator_attention',
             'expired_unsent'
         ))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep nonce allocation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_nonce_allocation() OWNER TO fiatless_schema_owner;

--
-- Name: protect_evm_sweep_reconciliation_case(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_evm_sweep_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    db_now TIMESTAMPTZ := clock_timestamp();
    has_started_fence_attempt BOOLEAN;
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
    IF OLD.status IN ('operator_attention','resolved') AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep reconciliation is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status IN ('pending','retry') AND NEW.status = 'running') OR
        (OLD.status IN ('pending','retry') AND
         NEW.status = 'operator_attention') OR
        (OLD.status = 'running' AND
         NEW.status IN ('retry','operator_attention','resolved'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep reconciliation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF OLD.status = 'running' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.reconciliation_case_id = OLD.id
               AND attempt.reconciliation_fencing_token =
                   OLD.lease_fencing_token
               AND attempt.status = 'started'
        ) INTO has_started_fence_attempt;
    END IF;

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF OLD.status = 'running' THEN
            IF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
               NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
               NEW.lease_fencing_token <> OLD.lease_fencing_token OR
               NEW.attempt_count <> OLD.attempt_count OR
               NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
               OLD.lease_expires_at <= db_now OR
               NEW.lease_expires_at < OLD.lease_expires_at OR
               NEW.lease_expires_at <= db_now THEN
                RAISE EXCEPTION 'invalid EVM sweep reconciliation heartbeat'
                    USING ERRCODE = '40001';
            END IF;
        ELSIF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
              NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
              NEW.lease_expires_at IS DISTINCT FROM OLD.lease_expires_at OR
              NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
              NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
              NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
              NEW.resolution_code IS DISTINCT FROM OLD.resolution_code OR
              NEW.resolution_actor_id IS DISTINCT FROM OLD.resolution_actor_id OR
              NEW.resolved_at IS DISTINCT FROM OLD.resolved_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation ownership and result can change only through a fenced transition'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status IN ('pending','retry') AND NEW.status = 'running' THEN
        IF OLD.next_attempt_at IS NULL OR OLD.next_attempt_at > db_now OR
           OLD.attempt_count >= OLD.max_attempts OR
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
        IF has_started_fence_attempt OR
           OLD.attempt_count >= OLD.max_attempts OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
           NEW.next_attempt_at IS NULL OR NEW.next_attempt_at < db_now OR
           NEW.last_safe_error_code IS NULL OR
           NEW.last_error_at IS NULL THEN
            RAISE EXCEPTION 'EVM sweep reconciliation retry requires terminalized send evidence and a classified schedule'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status IN ('pending','retry') AND
          NEW.status = 'operator_attention' THEN
        IF OLD.attempt_count < OLD.max_attempts OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'only exhausted EVM sweep reconciliation may escalate without a new claim'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'running' AND
          NEW.status IN ('operator_attention','resolved') THEN
        IF has_started_fence_attempt OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation completion requires its exact fenced attempt to be terminal'
                USING ERRCODE = '40001';
        END IF;
        IF NEW.status = 'resolved' AND
           NEW.resolution_actor_id IS DISTINCT FROM OLD.lease_owner THEN
            RAISE EXCEPTION 'resolved EVM sweep reconciliation must record its fenced worker'
                USING ERRCODE = '40001';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_reconciliation_case() OWNER TO fiatless_schema_owner;

--
-- Name: protect_evm_sweep_session_pre_sign_lifecycle(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep sessions cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('failed','cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep sessions are immutable'
            USING ERRCODE = '55000';
    END IF;
    -- A completed session is spent evidence. A newer session for the same asset
    -- may already exist, so reopening this one would put two live sessions on one
    -- asset behind the back of the partial unique index.
    IF OLD.completed_at IS NOT NULL AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'completed EVM sweep sessions are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.completed_at IS NOT NULL AND OLD.completed_at IS NULL THEN
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_items AS item
             WHERE item.session_id = NEW.id AND item.status = 'queued'
        ) THEN
            RAISE EXCEPTION
                'an EVM sweep session with queued items may not be completed'
                USING ERRCODE = '23514';
        END IF;
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
              JOIN public.evm_sweep_items AS item
                ON item.id = reservation.evm_sweep_item_id
             WHERE item.session_id = NEW.id AND reservation.status = 'active'
        ) THEN
            RAISE EXCEPTION
                'an EVM sweep session with an active fee hold may not be completed'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NEW.status = 'cancelled' AND
       OLD.status NOT IN ('queued','planning','planned') THEN
        RAISE EXCEPTION 'invalid EVM sweep session cancellation transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle() OWNER TO fiatless_schema_owner;

--
-- Name: protect_history_backfill_job_identity(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_history_backfill_job_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.status IN ('completed', 'failed', 'dead', 'cancelled') THEN
        RAISE EXCEPTION 'terminal history backfill jobs are immutable; create a new generation'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.wallet_id IS DISTINCT FROM OLD.wallet_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.stream IS DISTINCT FROM OLD.stream OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'history backfill job identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.frozen_upper_boundary IS NOT NULL AND (
       NEW.frozen_upper_boundary IS DISTINCT FROM OLD.frozen_upper_boundary OR
       NEW.boundary_captured_at IS DISTINCT FROM OLD.boundary_captured_at) THEN
        RAISE EXCEPTION 'history backfill upper boundary is frozen once captured'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_history_backfill_job_identity() OWNER TO fiatless_schema_owner;

--
-- Name: protect_idempotency_key_identity(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_idempotency_key_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.api_key_id IS DISTINCT FROM OLD.api_key_id OR
       NEW.idempotency_key IS DISTINCT FROM OLD.idempotency_key OR
       NEW.operation IS DISTINCT FROM OLD.operation OR
       NEW.request_hash IS DISTINCT FROM OLD.request_hash OR
       NEW.request_hash_algorithm IS DISTINCT FROM OLD.request_hash_algorithm OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'idempotency claim identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('completed', 'failed') AND (
       NEW.status IS DISTINCT FROM OLD.status OR
       NEW.resource_type IS DISTINCT FROM OLD.resource_type OR
       NEW.resource_id IS DISTINCT FROM OLD.resource_id OR
       NEW.response_status IS DISTINCT FROM OLD.response_status OR
       NEW.response_headers IS DISTINCT FROM OLD.response_headers OR
       NEW.response_body IS DISTINCT FROM OLD.response_body OR
       NEW.completed_at IS DISTINCT FROM OLD.completed_at) THEN
        RAISE EXCEPTION 'terminal idempotency response snapshot is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_idempotency_key_identity() OWNER TO fiatless_schema_owner;

--
-- Name: protect_outbound_broadcast_attempt(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_outbound_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound broadcast attempts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.attempt_number IS DISTINCT FROM OLD.attempt_number OR
       NEW.attempt_token IS DISTINCT FROM OLD.attempt_token OR
       NEW.withdrawal_fencing_token IS DISTINCT FROM OLD.withdrawal_fencing_token OR
       NEW.reconciliation_case_id IS DISTINCT FROM OLD.reconciliation_case_id OR
       NEW.reconciliation_fencing_token IS DISTINCT FROM OLD.reconciliation_fencing_token OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.worker_id IS DISTINCT FROM OLD.worker_id OR
       NEW.started_at IS DISTINCT FROM OLD.started_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbound broadcast attempt identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status <> 'started' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal outbound broadcast attempts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'started' AND NEW.status IN ('accepted', 'rejected', 'ambiguous')
    ) THEN
        RAISE EXCEPTION 'invalid outbound broadcast attempt status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_outbound_broadcast_attempt() OWNER TO fiatless_schema_owner;

--
-- Name: protect_outbound_canonical_reorg_case(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_outbound_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    expected_compensations BIGINT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound canonical reorg cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.chain_transaction_id IS DISTINCT FROM OLD.chain_transaction_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.evm_nonce_allocation_id IS DISTINCT FROM OLD.evm_nonce_allocation_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
       NEW.former_withdrawal_status IS DISTINCT FROM OLD.former_withdrawal_status OR
       NEW.former_transaction_state IS DISTINCT FROM OLD.former_transaction_state OR
       NEW.former_inclusion_block_id IS DISTINCT FROM OLD.former_inclusion_block_id OR
       NEW.former_inclusion_position IS DISTINCT FROM OLD.former_inclusion_position OR
       NEW.former_inclusion_block_hash IS DISTINCT FROM OLD.former_inclusion_block_hash OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.audit_event_id IS DISTINCT FROM OLD.audit_event_id OR
       NEW.detected_at IS DISTINCT FROM OLD.detected_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbound canonical reorg identity and evidence are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'resolved' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'resolved outbound canonical reorg cases are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'canonical reorg case updates require a lifecycle transition'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'open' AND NEW.status IN ('reappeared', 'operator_attention')) OR
        (OLD.status = 'reappeared' AND NEW.status IN ('operator_attention', 'resolved'))
    ) THEN
        RAISE EXCEPTION 'invalid outbound canonical reorg status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'open' AND NEW.status = 'reappeared' AND NOT EXISTS (
        SELECT 1
          FROM chain_transactions transaction
          JOIN chain_blocks block
            ON block.id = transaction.inclusion_block_id
           AND block.blockchain_id = transaction.blockchain_id
           AND block.block_hash = transaction.inclusion_block_hash
         WHERE transaction.id = NEW.chain_transaction_id
           AND transaction.blockchain_id = NEW.blockchain_id
           AND transaction.tx_hash = NEW.tx_hash
           AND transaction.state = 'confirmed'
           AND transaction.succeeded IS NOT NULL
           AND block.status = 'canonical'
           AND EXISTS (
               SELECT 1
                 FROM chain_events event
                WHERE event.chain_transaction_id = transaction.id
                  AND event.blockchain_id = transaction.blockchain_id
                  AND event.block_id = block.id
                  AND event.block_hash = block.block_hash
                  AND event.status = 'canonical'
           )
           AND (
               NEW.former_withdrawal_status IN ('broadcast', 'confirming') OR
               (NEW.former_withdrawal_status = 'confirmed' AND transaction.succeeded) OR
               (NEW.former_withdrawal_status = 'failed' AND NOT transaction.succeeded)
           )
    ) THEN
        RAISE EXCEPTION 'canonical reappearance requires the exact confirmed transaction and canonical inclusion'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'reappeared' AND NEW.status = 'resolved' THEN
        -- Counted, not assumed. Two is what a native transfer settles; an SPL
        -- payment that opened a token account settles three, and a failed one
        -- settles only its fee. The roots are immutable and there is one set per
        -- withdrawal, so this is the exact number of debits to undo and redo.
        SELECT count(*) INTO expected_compensations
          FROM project_asset_postings root
         WHERE root.withdrawal_id = NEW.withdrawal_id
           AND root.source_type = 'withdrawal_settlement';
        IF (
            (
                SELECT count(*)
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'orphan_reversal'
            ) <> expected_compensations OR
            (
                SELECT count(*)
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'reappearance_redebit'
            ) <> expected_compensations OR
            EXISTS (
                SELECT 1
                  FROM outbound_canonical_reorg_posting_links orphan_link
                 WHERE orphan_link.case_id = NEW.id
                   AND orphan_link.role = 'orphan_reversal'
                   AND NOT EXISTS (
                       SELECT 1
                         FROM outbound_canonical_reorg_posting_links redebit_link
                         JOIN project_asset_postings redebit
                           ON redebit.id = redebit_link.posting_id
                        WHERE redebit_link.case_id = NEW.id
                          AND redebit_link.role = 'reappearance_redebit'
                          AND redebit.reverses_posting_id = orphan_link.posting_id
                   )
            )
        ) THEN
            RAISE EXCEPTION 'canonical reorg resolution requires complete append-only compensation evidence'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF OLD.reappeared_at IS NOT NULL AND NEW.reappeared_at IS DISTINCT FROM OLD.reappeared_at THEN
        RAISE EXCEPTION 'canonical reappearance evidence is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.operator_attention_at IS NOT NULL AND
       NEW.operator_attention_at IS DISTINCT FROM OLD.operator_attention_at THEN
        RAISE EXCEPTION 'canonical reorg operator-attention evidence is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'canonical reorg update time cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_outbound_canonical_reorg_case() OWNER TO fiatless_schema_owner;

--
-- Name: protect_outbound_reconciliation_case(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_outbound_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    audit_project UUID;
    exact_no_send_deferral BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound reconciliation cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.broadcast_attempt_id IS DISTINCT FROM OLD.broadcast_attempt_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbound reconciliation case identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.attention_requested_at IS NOT NULL AND (
       NEW.attention_reason_code IS DISTINCT FROM OLD.attention_reason_code OR
       NEW.attention_requested_at IS DISTINCT FROM OLD.attention_requested_at) THEN
        RAISE EXCEPTION 'operator-attention evidence is immutable once requested'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('resolved', 'cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal outbound reconciliation cases are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status IN ('pending', 'retry') AND NEW.status IN ('running', 'operator_attention', 'cancelled')) OR
        (OLD.status = 'running' AND NEW.status IN ('retry', 'resolved', 'operator_attention', 'cancelled')) OR
        (OLD.status = 'operator_attention' AND NEW.status IN ('resolved', 'cancelled'))
    ) THEN
        RAISE EXCEPTION 'invalid outbound reconciliation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN ('pending', 'retry') AND NEW.status = 'running' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.last_attempt_at IS NULL THEN
            RAISE EXCEPTION 'reconciliation claim must increment its fence/attempt and record attempt time exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'reconciliation lease fencing token may change only on claim'
            USING ERRCODE = '23514';
    END IF;

    exact_no_send_deferral := OLD.status = 'running' AND NEW.status = 'retry' AND
        OLD.attempt_count > 0 AND NEW.attempt_count = OLD.attempt_count - 1 AND
        NEW.last_safe_error_code = 'canonical_send_deferred' AND
        NEW.last_error_at IS NOT NULL AND EXISTS (
            SELECT 1
              FROM outbound_broadcast_attempts AS attempt
             WHERE attempt.reconciliation_case_id = OLD.id
               AND attempt.reconciliation_fencing_token = OLD.lease_fencing_token
               AND attempt.signed_transaction_intent_id = OLD.signed_transaction_intent_id
               AND attempt.withdrawal_id = OLD.withdrawal_id
               AND attempt.blockchain_id = OLD.blockchain_id
               AND attempt.status = 'rejected'
               AND attempt.safe_error_code = 'canonical_send_deferred'
               AND attempt.safe_context =
                   '{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"canonical_send_deferred"}'::jsonb
               AND attempt.completed_at IS NOT NULL
        );
    IF NOT (OLD.status IN ('pending', 'retry') AND NEW.status = 'running') AND
       NEW.attempt_count IS DISTINCT FROM OLD.attempt_count AND
       NOT exact_no_send_deferral THEN
        RAISE EXCEPTION 'reconciliation attempt count may change only on a fenced claim or exact no-send deferral'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'running' AND NEW.status = 'running' AND (
       NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
       NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
       NEW.lease_expires_at < OLD.lease_expires_at) THEN
        RAISE EXCEPTION 'running reconciliation lease ownership is fenced and expiry cannot decrease'
            USING ERRCODE = '40001';
    END IF;
    IF NEW.resolution_audit_event_id IS NOT NULL THEN
        SELECT audit.project_id
          INTO audit_project
          FROM audit_events audit
         WHERE audit.id = NEW.resolution_audit_event_id;
        IF NOT FOUND OR audit_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'reconciliation audit event must belong to the project'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF OLD.status = 'operator_attention' AND NEW.status IN ('resolved', 'cancelled') THEN
        IF NEW.resolution_audit_event_id IS NULL THEN
            RAISE EXCEPTION 'operator reconciliation resolution requires an audit event'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_outbound_reconciliation_case() OWNER TO fiatless_schema_owner;

--
-- Name: protect_outbox_event_identity(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_outbox_event_identity() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.published_at IS NOT NULL THEN
        RAISE EXCEPTION 'published outbox events are immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.deduplication_key IS DISTINCT FROM OLD.deduplication_key OR
       NEW.event_type IS DISTINCT FROM OLD.event_type OR
       NEW.aggregate_type IS DISTINCT FROM OLD.aggregate_type OR
       NEW.aggregate_id IS DISTINCT FROM OLD.aggregate_id OR
       NEW.schema_version IS DISTINCT FROM OLD.schema_version OR
       NEW.payload IS DISTINCT FROM OLD.payload OR
       NEW.occurred_at IS DISTINCT FROM OLD.occurred_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbox event identity and payload are immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_outbox_event_identity() OWNER TO fiatless_schema_owner;

--
-- Name: protect_project_asset_account(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_project_asset_account() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    posting_balance NUMERIC;
    reserved_balance NUMERIC;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'project asset accounts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'project asset account identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'closed' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'closed project asset accounts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'active' AND NEW.status IN ('frozen', 'closed')) OR
        (OLD.status = 'frozen' AND NEW.status IN ('active', 'closed'))
    ) THEN
        RAISE EXCEPTION 'invalid project asset account status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status THEN
        IF NEW.lock_version <> OLD.lock_version + 1 THEN
            RAISE EXCEPTION 'project asset account status transition must increment lock_version exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lock_version IS DISTINCT FROM OLD.lock_version THEN
        RAISE EXCEPTION 'project asset account lock_version may change only with status'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status = 'closed' THEN
        SELECT COALESCE(SUM(
                   CASE WHEN direction = 'credit' THEN amount ELSE -amount END
               ), 0)
          INTO posting_balance
          FROM public.project_asset_postings
         WHERE project_asset_account_id = OLD.id;
        SELECT COALESCE(SUM(amount), 0)
          INTO reserved_balance
          FROM public.active_project_asset_holds
         WHERE project_asset_account_id = OLD.id;
        IF posting_balance <> 0 OR reserved_balance <> 0 THEN
            RAISE EXCEPTION 'project asset account must have zero posted and reserved balance before closing'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_project_asset_account() OWNER TO fiatless_schema_owner;

--
-- Name: protect_webhook_delivery(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_webhook_delivery() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'webhook deliveries cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.outbox_event_id IS DISTINCT FROM OLD.outbox_event_id OR
       NEW.webhook_endpoint_id IS DISTINCT FROM OLD.webhook_endpoint_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.replay_generation IS DISTINCT FROM OLD.replay_generation OR
       NEW.replayed_from_delivery_id IS DISTINCT FROM OLD.replayed_from_delivery_id OR
       NEW.replay_requested_by IS DISTINCT FROM OLD.replay_requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'webhook delivery identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('delivered', 'failed') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal webhook deliveries are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'webhook delivery updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'pending' AND NEW.status = 'delivering') OR
        (OLD.status = 'delivering' AND
         NEW.status IN ('pending', 'delivered', 'failed'))
    ) THEN
        RAISE EXCEPTION 'invalid webhook delivery transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'pending' AND NEW.status = 'delivering' AND (
        NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
        NEW.attempt_count <> OLD.attempt_count + 1 OR
        NEW.last_attempt_at IS NULL
    ) THEN
        RAISE EXCEPTION 'webhook delivery claim must advance its fence and attempt exactly once'
            USING ERRCODE = '40001';
    END IF;
    IF OLD.status = 'delivering' AND (
        NEW.lease_fencing_token <> OLD.lease_fencing_token OR
        NEW.attempt_count <> OLD.attempt_count
    ) THEN
        RAISE EXCEPTION 'webhook delivery result cannot rewrite its claim fence'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_webhook_delivery() OWNER TO fiatless_schema_owner;

--
-- Name: protect_webhook_endpoint(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_webhook_endpoint() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'webhook endpoints cannot be deleted; disable them instead'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.url IS DISTINCT FROM OLD.url OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'webhook endpoint identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.secret_version < OLD.secret_version THEN
        RAISE EXCEPTION 'webhook endpoint secret version cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'webhook endpoint updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_webhook_endpoint() OWNER TO fiatless_schema_owner;

--
-- Name: protect_withdrawal_identity_and_lifecycle(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_withdrawal_identity_and_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.source IS DISTINCT FROM OLD.source OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.destination_type IS DISTINCT FROM OLD.destination_type OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.destination_tag IS DISTINCT FROM OLD.destination_tag OR
       NEW.destination_memo IS DISTINCT FROM OLD.destination_memo OR
       NEW.fee_policy IS DISTINCT FROM OLD.fee_policy OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('confirmed', 'failed', 'cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed', 'cancelled')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status = 'queued' AND
         public.xrpl_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id)) OR
        -- A queued XRPL withdrawal may follow its own transaction onto the
        -- chain, and only the exact hash it signed.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.signed_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.tx_hash
                -- Migration 68's guard, reproduced. A reverted row is not a
                -- landing; dropping this here would silently widen the XRPL
                -- lane while adding the Bitcoin one.
                AND landed.state <> 'reverted'
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.protocol = 'xrpl'
                AND signed.tx_hash = NEW.tx_hash)) OR
        -- And so may a queued Bitcoin withdrawal, over any of its own intents:
        -- they all spend one reservation, so they name one payment.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.bitcoin_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.txid
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.txid = NEW.tx_hash
                AND landed.state <> 'reverted'))
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_withdrawal_identity_and_lifecycle() OWNER TO fiatless_schema_owner;

--
-- Name: protect_withdrawal_lease_fence(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_withdrawal_lease_fence() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.lease_fencing_token < OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'withdrawal lease fencing token cannot decrease'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status = 'queued' AND NEW.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.last_attempt_at IS NULL THEN
            RAISE EXCEPTION 'a withdrawal signing claim must increment its fence/attempt and record attempt time exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'withdrawal lease fencing token may change only when queued work is claimed for signing'
            USING ERRCODE = '23514';
    END IF;
    IF NOT (OLD.status = 'queued' AND NEW.status = 'signing') AND
       NEW.attempt_count IS DISTINCT FROM OLD.attempt_count THEN
        RAISE EXCEPTION 'withdrawal attempt count may change only on a fenced signing claim'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'signing' AND NEW.status = 'signing' AND (
       NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
       NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
       NEW.lease_expires_at < OLD.lease_expires_at) THEN
        RAISE EXCEPTION 'running withdrawal lease ownership is fenced and expiry cannot decrease'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_withdrawal_lease_fence() OWNER TO fiatless_schema_owner;

--
-- Name: protect_withdrawal_reservation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_withdrawal_reservation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    posting_account UUID;
    posting_withdrawal UUID;
    posting_project UUID;
    posting_blockchain UUID;
    posting_asset UUID;
    posting_amount NUMERIC;
    posting_direction VARCHAR(8);
    posting_role VARCHAR(32);
    posting_source VARCHAR(32);
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'withdrawal reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.project_asset_account_id IS DISTINCT FROM OLD.project_asset_account_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.purpose IS DISTINCT FROM OLD.purpose OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.withdrawal_fencing_token IS DISTINCT FROM OLD.withdrawal_fencing_token OR
       NEW.reservation_token IS DISTINCT FROM OLD.reservation_token OR
       NEW.reserved_by IS DISTINCT FROM OLD.reserved_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal reservation identity and amount are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('consumed', 'released') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal withdrawal reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'active' AND NEW.status IN ('consumed', 'released')
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal reservation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'consumed' THEN
        SELECT project_asset_account_id, withdrawal_id, project_id, blockchain_id,
               chain_asset_id, amount, direction, role, source_type
          INTO posting_account, posting_withdrawal, posting_project,
               posting_blockchain, posting_asset, posting_amount,
               posting_direction, posting_role, posting_source
          FROM project_asset_postings
         WHERE id = NEW.settlement_posting_id;
        IF NOT FOUND OR
           posting_account IS DISTINCT FROM NEW.project_asset_account_id OR
           posting_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
           posting_project IS DISTINCT FROM NEW.project_id OR
           posting_blockchain IS DISTINCT FROM NEW.blockchain_id OR
           posting_asset IS DISTINCT FROM NEW.chain_asset_id OR
           posting_direction <> 'debit' OR
           posting_amount > NEW.amount OR
           posting_source <> 'withdrawal_settlement' OR
           (NEW.purpose = 'principal' AND (
               posting_role <> 'principal' OR
               posting_amount IS DISTINCT FROM NEW.amount
           )) OR
           (NEW.purpose = 'network_fee' AND posting_role <> 'network_fee') THEN
            RAISE EXCEPTION 'reservation consumption must reference its matching settlement debit within the held amount'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_withdrawal_reservation() OWNER TO fiatless_schema_owner;

--
-- Name: protect_xrpl_account_reserve(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_xrpl_account_reserve() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'XRPL account reserve observations are not deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.observed_ledger < OLD.observed_ledger THEN
        RAISE EXCEPTION
            'XRPL account % reserve observation moves backwards from ledger % to %',
            OLD.account_address, OLD.observed_ledger, NEW.observed_ledger
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_xrpl_account_reserve() OWNER TO fiatless_schema_owner;

--
-- Name: protect_xrpl_supported_issuer(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_xrpl_supported_issuer() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    dependents BIGINT;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'an XRPL issuer approval is immutable; withdraw it and approve again'
            USING ERRCODE = '55000';
    END IF;
    SELECT count(*) INTO dependents
      FROM public.chain_assets AS asset
     WHERE asset.blockchain_id = OLD.blockchain_id
       AND asset.standard = 'xrpl_issued'
       AND asset.identity ->> 'issuer' = OLD.issuer_address;
    IF dependents > 0 THEN
        -- chain_assets rows cannot be deleted, so this would leave an admitted,
        -- decodable asset whose issuer the policy no longer names -- a state no
        -- later check could distinguish from one that was never approved.
        RAISE EXCEPTION
            'cannot withdraw XRPL issuer %: % admitted asset(s) name it',
            OLD.issuer_address, dependents
            USING ERRCODE = '55000';
    END IF;
    RETURN OLD;
END;
$$;


ALTER FUNCTION public.protect_xrpl_supported_issuer() OWNER TO fiatless_schema_owner;

--
-- Name: protect_xrpl_trust_line(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.protect_xrpl_trust_line() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    asset_standard TEXT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        -- A deleted line reads exactly like one that was never provisioned, and
        -- the two are different facts. A closed line is recorded by observing it
        -- with a zero limit, not by removing the row.
        RAISE EXCEPTION 'XRPL trust line observations are not deleted'
            USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'UPDATE' THEN
        IF NEW.observed_ledger < OLD.observed_ledger THEN
            RAISE EXCEPTION
                'XRPL trust line for % observation moves backwards from ledger % to %',
                OLD.account_address, OLD.observed_ledger, NEW.observed_ledger
                USING ERRCODE = '55000';
        END IF;
        IF NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
           NEW.account_address IS DISTINCT FROM OLD.account_address OR
           NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id THEN
            RAISE EXCEPTION 'XRPL trust line identity is immutable'
                USING ERRCODE = '55000';
        END IF;
        RETURN NEW;
    END IF;

    SELECT asset.standard INTO asset_standard
      FROM public.chain_assets AS asset
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL trust line asset does not belong to this network'
            USING ERRCODE = '23503';
    END IF;
    IF asset_standard <> 'xrpl_issued' THEN
        -- XRP needs no trust line. A row here for the native asset would make
        -- every issued-currency guard below answerable for an asset it does not
        -- govern.
        RAISE EXCEPTION 'only an xrpl_issued asset has a trust line, got %', asset_standard
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.protect_xrpl_trust_line() OWNER TO fiatless_schema_owner;

--
-- Name: reject_asset_allowlist_revision_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_asset_allowlist_revision_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'asset allowlist revisions are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_asset_allowlist_revision_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_audit_event_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_audit_event_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'audit events are append-only'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_audit_event_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_bitcoin_sweep_intent_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_bitcoin_sweep_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'Bitcoin sweep intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_bitcoin_sweep_intent_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_bitcoin_sweep_link_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_bitcoin_sweep_link_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'Bitcoin sweep transaction links are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_bitcoin_sweep_link_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_bitcoin_transaction_intent_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_bitcoin_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'Bitcoin transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_bitcoin_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_blockchain_codec_identity_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_blockchain_codec_identity_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.id IS DISTINCT FROM NEW.id
        OR OLD.chain_id IS DISTINCT FROM NEW.chain_id
        OR OLD.network IS DISTINCT FROM NEW.network THEN
        RAISE EXCEPTION 'blockchain codec identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.reject_blockchain_codec_identity_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_chain_asset_identity_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_chain_asset_identity_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'chain asset identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.id IS DISTINCT FROM NEW.id
        OR OLD.legacy_token_id IS DISTINCT FROM NEW.legacy_token_id
        OR OLD.blockchain_id IS DISTINCT FROM NEW.blockchain_id
        OR OLD.asset_key IS DISTINCT FROM NEW.asset_key
        OR OLD.standard IS DISTINCT FROM NEW.standard
        OR OLD.amount_model IS DISTINCT FROM NEW.amount_model
        OR OLD.decimals IS DISTINCT FROM NEW.decimals
        OR OLD.identity IS DISTINCT FROM NEW.identity
        OR OLD.registered_revision IS DISTINCT FROM NEW.registered_revision THEN
        RAISE EXCEPTION 'chain asset identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.reject_chain_asset_identity_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_chain_codec_identity_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_chain_codec_identity_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF OLD.id IS DISTINCT FROM NEW.id OR OLD.code IS DISTINCT FROM NEW.code THEN
        RAISE EXCEPTION 'chain codec identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.reject_chain_codec_identity_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_chain_runtime_identity_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_chain_runtime_identity_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'chain runtime identities are immutable; insert an explicit binding before activation'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_chain_runtime_identity_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_chain_signer_binding_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_chain_signer_binding_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'chain signer bindings are immutable; provision a reviewed binding before activation'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_chain_signer_binding_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_confirmation_policy_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_confirmation_policy_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'confirmation policies are immutable; create a new version'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_confirmation_policy_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_deposit_requested_asset_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_deposit_requested_asset_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'requested deposit assets are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_deposit_requested_asset_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_evm_sweep_balance_observation_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_evm_sweep_balance_observation_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep balance observations are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_balance_observation_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_evm_sweep_canonical_reorg_account_fence_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_evm_sweep_canonical_reorg_account_fence_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep canonical reorg account fences are append-only'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_canonical_reorg_account_fence_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_evm_sweep_erc20_balance_observation_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_evm_sweep_erc20_balance_observation_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep ERC-20 balance observations are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_erc20_balance_observation_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_evm_sweep_erc20_plan_leg_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_evm_sweep_erc20_plan_leg_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep ERC-20 plan legs are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_erc20_plan_leg_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_evm_sweep_erc20_plan_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_evm_sweep_erc20_plan_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep ERC-20 plans are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_erc20_plan_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_evm_sweep_native_plan_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_evm_sweep_native_plan_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep native plans are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_native_plan_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_evm_sweep_signed_intent_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_evm_sweep_signed_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'signed EVM sweep transaction identity and bytes are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_signed_intent_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_evm_sweep_transaction_link_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_evm_sweep_transaction_link_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep transaction links are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_transaction_link_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_fiatless_sweep_writer_lock_ticket_update(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF pg_has_role(current_user, 'fiatless_sweep_writer', 'MEMBER') OR
       pg_has_role(session_user, 'fiatless_sweep_writer', 'MEMBER') THEN
        RAISE EXCEPTION 'fiatless_sweep_writer lock-ticket columns cannot be updated'
            USING ERRCODE = '42501';
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update() OWNER TO fiatless_schema_owner;

--
-- Name: reject_history_backfill_job_asset_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_history_backfill_job_asset_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'history backfill job asset snapshots are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_history_backfill_job_asset_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_outbound_canonical_reorg_link_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_outbound_canonical_reorg_link_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'outbound canonical reorg ownership links are append-only'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_outbound_canonical_reorg_link_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_project_asset_account_closure_v1(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_project_asset_account_closure_v1() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.status = 'closed' AND (TG_OP = 'INSERT' OR OLD.status <> 'closed') THEN
        RAISE EXCEPTION 'project asset account closure is disabled in v1'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.reject_project_asset_account_closure_v1() OWNER TO fiatless_schema_owner;

--
-- Name: FUNCTION reject_project_asset_account_closure_v1(); Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON FUNCTION public.reject_project_asset_account_closure_v1() IS 'V1 reorg safety: durable project asset ledger accounts may be frozen and reopened, but may not newly enter the terminal closed state.';

--
-- Name: reject_project_asset_posting_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_project_asset_posting_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'project asset postings are append-only'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_project_asset_posting_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_project_chain_transaction_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_project_chain_transaction_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'project transaction visibility links are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_project_chain_transaction_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_release_of_signed_bitcoin_reservation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_release_of_signed_bitcoin_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    signed_intent UUID;
BEGIN
    IF NEW.status <> 'released' OR OLD.status = 'released' THEN
        RETURN NEW;
    END IF;
    SELECT intent.signed_transaction_intent_id INTO signed_intent
      FROM public.bitcoin_transaction_intents AS intent
     WHERE intent.reservation_id = NEW.id
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'bitcoin reservation % was signed by intent % and cannot be released; a signed Bitcoin transaction never expires, so the coins must be observed spent and the reservation consumed instead',
            NEW.id, signed_intent
            USING ERRCODE = '55000';
    END IF;
    SELECT sweep_intent.id INTO signed_intent
      FROM public.bitcoin_sweep_intents AS sweep_intent
     WHERE sweep_intent.reservation_id = NEW.id
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'bitcoin reservation % was signed by sweep intent % and cannot be released; a signed Bitcoin transaction never expires, so the coins must be observed spent and the reservation consumed instead',
            NEW.id, signed_intent
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.reject_release_of_signed_bitcoin_reservation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_signed_transaction_intent_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_signed_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'signed transaction identity and bytes are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_signed_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_solana_sweep_transaction_intent_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_solana_sweep_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    RAISE EXCEPTION 'Solana sweep transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_solana_sweep_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_solana_transaction_intent_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_solana_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'Solana transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_solana_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_tron_sweep_transaction_intent_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_tron_sweep_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    RAISE EXCEPTION 'Tron sweep transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_tron_sweep_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_tron_transaction_intent_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_tron_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'Tron transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_tron_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_xrpl_sweep_account_reserve_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_xrpl_sweep_account_reserve_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    -- Immutable, unlike migration 93's per-account table, which deliberately
    -- moves forward. That one is a current-state cache the withdrawal lane
    -- refuses against; this one is EVIDENCE a plan was built from, and a plan is
    -- immutable. Letting it move would let a replay recompute a retain the
    -- committed plan does not carry.
    RAISE EXCEPTION 'XRPL sweep reserve observations are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_xrpl_sweep_account_reserve_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_xrpl_sweep_transaction_intent_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_xrpl_sweep_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    RAISE EXCEPTION 'XRPL sweep transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_xrpl_sweep_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: reject_xrpl_transaction_intent_mutation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.reject_xrpl_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'XRPL transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_xrpl_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

--
-- Name: validate_bitcoin_sweep_run_reservation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_bitcoin_sweep_run_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    reservation_purpose TEXT;
    reservation_project UUID;
    reservation_blockchain UUID;
BEGIN
    IF NEW.reservation_id IS NULL THEN
        RETURN NEW;
    END IF;
    SELECT purpose, project_id, blockchain_id
      INTO reservation_purpose, reservation_project, reservation_blockchain
      FROM public.bitcoin_utxo_reservations
     WHERE id = NEW.reservation_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'bitcoin sweep run % names reservation % which does not exist',
            NEW.id, NEW.reservation_id
            USING ERRCODE = '23503';
    END IF;
    IF reservation_purpose IS DISTINCT FROM 'consolidation' THEN
        RAISE EXCEPTION 'bitcoin sweep run % names a % reservation, not a consolidation',
            NEW.id, reservation_purpose
            USING ERRCODE = '23514';
    END IF;
    IF reservation_project IS DISTINCT FROM NEW.project_id OR
       reservation_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'bitcoin sweep run % and its reservation disagree about project or network',
            NEW.id
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_bitcoin_sweep_run_reservation() OWNER TO fiatless_schema_owner;

--
-- Name: validate_chain_block_confirmation_links(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_chain_block_confirmation_links() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM chain_transactions transaction_snapshot
         WHERE transaction_snapshot.inclusion_block_id = NEW.id
           AND transaction_snapshot.blockchain_id = NEW.blockchain_id
           AND transaction_snapshot.state IN ('confirming', 'confirmed')
           AND (
               NEW.status <> 'canonical' OR
               transaction_snapshot.inclusion_position IS DISTINCT FROM NEW.position OR
               transaction_snapshot.inclusion_block_hash IS DISTINCT FROM NEW.block_hash
           )
    ) THEN
        RAISE EXCEPTION 'canonical inclusion block still has confirming or confirmed transactions'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_chain_block_confirmation_links() OWNER TO fiatless_schema_owner;

--
-- Name: validate_chain_transaction_snapshot(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_chain_transaction_snapshot() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    policy_mode VARCHAR(32);
    policy_required BIGINT;
    policy_target VARCHAR(32);
    block_position BIGINT;
    block_status VARCHAR(16);
    canonical_block_hash TEXT;
BEGIN
    IF TG_OP = 'UPDATE' AND (
        NEW.id IS DISTINCT FROM OLD.id OR
        NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
        NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
        NEW.effective_policy_id IS DISTINCT FROM OLD.effective_policy_id OR
        NEW.effective_policy_version IS DISTINCT FROM OLD.effective_policy_version OR
        NEW.confirmation_mode IS DISTINCT FROM OLD.confirmation_mode OR
        NEW.required_confirmation_count IS DISTINCT FROM OLD.required_confirmation_count OR
        NEW.target_phase IS DISTINCT FROM OLD.target_phase OR
        NEW.created_at IS DISTINCT FROM OLD.created_at
    ) THEN
        RAISE EXCEPTION 'chain transaction identity and confirmation policy snapshot are immutable'
            USING ERRCODE = '55000';
    END IF;

    SELECT mode, required_confirmation_count, target_phase
      INTO policy_mode, policy_required, policy_target
      FROM confirmation_policies
     WHERE id = NEW.effective_policy_id
       AND version = NEW.effective_policy_version
       AND blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'confirmation policy version does not belong to transaction blockchain'
            USING ERRCODE = '23503';
    END IF;

    IF NEW.confirmation_mode IS DISTINCT FROM policy_mode OR
       NEW.required_confirmation_count IS DISTINCT FROM policy_required OR
       NEW.target_phase IS DISTINCT FROM policy_target THEN
        RAISE EXCEPTION 'chain transaction confirmation snapshot differs from effective policy version'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.inclusion_block_id IS NOT NULL THEN
        SELECT position, status, block_hash
          INTO block_position, block_status, canonical_block_hash
          FROM chain_blocks
         WHERE id = NEW.inclusion_block_id
           AND blockchain_id = NEW.blockchain_id;

        IF NOT FOUND THEN
            RAISE EXCEPTION 'inclusion block does not belong to transaction blockchain'
                USING ERRCODE = '23503';
        END IF;
        IF block_status = 'skipped' OR
           block_position IS DISTINCT FROM NEW.inclusion_position OR
           canonical_block_hash IS DISTINCT FROM NEW.inclusion_block_hash THEN
            RAISE EXCEPTION 'inclusion block is skipped or its position/hash differs from transaction inclusion'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.state IN ('confirming', 'confirmed') AND block_status <> 'canonical' THEN
            RAISE EXCEPTION 'confirming or confirmed transaction must reference a canonical inclusion block'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_chain_transaction_snapshot() OWNER TO fiatless_schema_owner;

--
-- Name: validate_deposit_requested_asset_state(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_deposit_requested_asset_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    configured_state VARCHAR(32);
    configured_deposit BOOLEAN;
    configured_revision BIGINT;
BEGIN
    SELECT state, deposit_enabled, allowlist_revision
      INTO configured_state, configured_deposit, configured_revision
      FROM chain_asset_states
     WHERE chain_asset_id = NEW.chain_asset_id
       AND blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'requested deposit asset does not belong to wallet blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF configured_state <> 'active' OR NOT configured_deposit THEN
        RAISE EXCEPTION 'requested deposit asset is not active for deposits'
            USING ERRCODE = '23514';
    END IF;
    IF configured_revision IS DISTINCT FROM NEW.allowlist_revision THEN
        RAISE EXCEPTION 'requested deposit asset allowlist revision is stale'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_deposit_requested_asset_state() OWNER TO fiatless_schema_owner;

--
-- Name: validate_deposit_wallet_attachment(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_deposit_wallet_attachment() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    attached_address TEXT;
BEGIN
    IF NEW.wallet_id IS NULL THEN
        RETURN NEW;
    END IF;

    SELECT wallet.address
      INTO attached_address
      FROM wallets wallet
      JOIN wallet_meta metadata ON metadata.id = wallet.meta_id
     WHERE wallet.id = NEW.wallet_id
       AND metadata.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'deposit wallet attachment does not belong to requested blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF attached_address IS DISTINCT FROM NEW.address THEN
        RAISE EXCEPTION 'deposit wallet address differs from attached wallet address'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_deposit_wallet_attachment() OWNER TO fiatless_schema_owner;

--
-- Name: validate_evm_nonce_state_network(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_evm_nonce_state_network() RETURNS trigger
    LANGUAGE plpgsql
    AS $_$
DECLARE
    chain_code TEXT;
BEGIN
    SELECT chain.code
      INTO chain_code
      FROM blockchains blockchain
      JOIN chains chain ON chain.id = blockchain.chain_id
     WHERE blockchain.id = NEW.blockchain_id;
    IF NOT FOUND OR NOT (
        chain_code IN ('ethereum', 'bsc', 'tron', 'solana', 'xrpl') OR
        chain_code ~ '^evm-[1-9][0-9]*$' OR
        chain_code ~ '^tron-[a-z0-9-]+$' OR
        chain_code ~ '^solana-[a-z0-9-]+$' OR
        chain_code ~ '^xrpl-[a-z0-9-]+$'
    ) THEN
        RAISE EXCEPTION 'account nonce state requires a supported EVM, Tron, Solana or XRPL network'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$_$;


ALTER FUNCTION public.validate_evm_nonce_state_network() OWNER TO fiatless_schema_owner;

--
-- Name: validate_evm_sweep_canonical_reorg_case_fences(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    fenced_purposes INTEGER;
BEGIN
    IF NEW.status <> 'resolved' THEN
        -- The principal fence is mandatory; the fee fence is a second row only
        -- when the fee account differs, so at least one must exist and the
        -- principal one must be present.
        SELECT count(*) INTO fenced_purposes
          FROM public.evm_sweep_canonical_reorg_account_fences AS fence
         WHERE fence.case_id = NEW.id AND fence.purpose = 'principal';
        IF fenced_purposes <> 1 THEN
            RAISE EXCEPTION 'unresolved EVM sweep canonical reorg case must fence its principal account'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_canonical_reorg_account_fences AS fence
          JOIN public.project_asset_accounts AS account
            ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND EXISTS (
               SELECT 1
                 FROM public.evm_sweep_canonical_reorg_cases AS owner
                 JOIN public.evm_sweep_canonical_reorg_account_fences AS owner_fence
                   ON owner_fence.case_id = owner.id
                WHERE owner_fence.project_asset_account_id = fence.project_asset_account_id
                  AND owner.status <> 'resolved'
           )
           AND (
               account.status <> 'frozen' OR
               account.status_reason_code IS DISTINCT FROM 'evm_sweep_canonical_reorg'
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case account ownership and frozen state diverged'
            USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences() OWNER TO fiatless_schema_owner;

--
-- Name: validate_history_backfill_job_asset_snapshot(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_history_backfill_job_asset_snapshot() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.job_protocol = 0 THEN
        RETURN NEW;
    END IF;
    IF NOT EXISTS (
        SELECT 1
        FROM history_backfill_job_assets snapshot
        WHERE snapshot.history_backfill_job_id = NEW.id
    ) THEN
        RAISE EXCEPTION 'history backfill job % has no immutable asset snapshot', NEW.id
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_history_backfill_job_asset_snapshot() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_bitcoin_sweep_broadcast_attempt(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    run_status TEXT;
    run_fence BIGINT;
    run_owner TEXT;
    run_blockchain UUID;
    intent_run UUID;
    intent_bytes BYTEA;
BEGIN
    IF NEW.status <> 'started' OR NEW.completed_at IS NOT NULL THEN
        RAISE EXCEPTION 'a new Bitcoin sweep broadcast attempt must start open'
            USING ERRCODE = '23514';
    END IF;

    SELECT status, lease_fencing_token, lease_owner, blockchain_id
      INTO run_status, run_fence, run_owner, run_blockchain
      FROM public.bitcoin_sweep_runs
     WHERE id = NEW.run_id
     FOR UPDATE;
    IF NOT FOUND OR run_status <> 'signing' OR
       run_fence IS DISTINCT FROM NEW.run_fencing_token OR
       run_owner IS DISTINCT FROM NEW.worker_id OR
       run_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt was created by a stale or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT run_id, signed_transaction_bytes
      INTO intent_run, intent_bytes
      FROM public.bitcoin_sweep_intents
     WHERE id = NEW.sweep_intent_id;
    IF NOT FOUND OR intent_run IS DISTINCT FROM NEW.run_id THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt names an intent of another run'
            USING ERRCODE = '23514';
    END IF;
    -- THE POINT OF THE ORDERING. An attempt says "these bytes were handed to a
    -- node". Opening one over an intent that never persisted its bytes would
    -- record a send nothing could ever reproduce, which is the state this
    -- migration exists to make unrepresentable.
    IF intent_bytes IS NULL THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt requires its intent''s exact signed bytes'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_bitcoin_sweep_intent(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_bitcoin_sweep_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    run_reservation UUID;
    run_project UUID;
    run_blockchain UUID;
    reserved_sat BIGINT;
    reserved_inputs INTEGER;
    reservation_status TEXT;
BEGIN
    SELECT reservation_id, project_id, blockchain_id
      INTO run_reservation, run_project, run_blockchain
      FROM public.bitcoin_sweep_runs
     WHERE id = NEW.run_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'bitcoin sweep intent names run % which does not exist', NEW.run_id
            USING ERRCODE = '23503';
    END IF;
    IF run_reservation IS DISTINCT FROM NEW.reservation_id THEN
        RAISE EXCEPTION 'bitcoin sweep intent reserves % but its run holds %',
            NEW.reservation_id, run_reservation
            USING ERRCODE = '23514';
    END IF;
    IF run_project IS DISTINCT FROM NEW.project_id OR
       run_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'bitcoin sweep intent and its run disagree about project or network'
            USING ERRCODE = '23514';
    END IF;

    SELECT reserved_amount_sat, input_count, status
      INTO reserved_sat, reserved_inputs, reservation_status
      FROM public.bitcoin_utxo_reservations
     WHERE id = NEW.reservation_id;
    IF reservation_status IS DISTINCT FROM 'active' THEN
        RAISE EXCEPTION 'bitcoin sweep intent signs over a % reservation', reservation_status
            USING ERRCODE = '23514';
    END IF;
    -- The transaction must spend the reservation ENTIRELY. A consolidation that
    -- quietly left some reserved coins unspent would hold them out of the
    -- selectable set forever while claiming to have swept them.
    IF NEW.input_total_sat IS DISTINCT FROM reserved_sat OR
       NEW.input_count IS DISTINCT FROM reserved_inputs THEN
        RAISE EXCEPTION
            'bitcoin sweep intent spends % sat over % inputs but reservation % holds % sat over % inputs',
            NEW.input_total_sat, NEW.input_count, NEW.reservation_id,
            reserved_sat, reserved_inputs
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_bitcoin_sweep_intent() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_bitcoin_transaction_intent(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_bitcoin_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_project UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    intent_hash TEXT;
    withdrawal_asset UUID;
    asset_standard TEXT;
    reservation_network UUID;
    reservation_project UUID;
    reservation_withdrawal UUID;
    reservation_purpose TEXT;
    reservation_status TEXT;
    reservation_inputs INTEGER;
    reservation_amount BIGINT;
    conflicting_intent UUID;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.project_id,
           intent.blockchain_id, intent.chain_asset_id, intent.tx_hash
      INTO intent_protocol, intent_withdrawal, intent_project,
           intent_blockchain, intent_asset, intent_hash
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Bitcoin transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'bitcoin' THEN
        RAISE EXCEPTION 'Bitcoin transaction intent must describe a bitcoin protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_project IS DISTINCT FROM NEW.project_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Bitcoin transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;
    -- One transaction, one identity. If these could differ, the broadcast lane
    -- would watch for one hash while the signed bytes produced another, and a
    -- confirmed send would look forever unconfirmed.
    IF intent_hash IS DISTINCT FROM NEW.txid THEN
        RAISE EXCEPTION 'Bitcoin transaction intent txid % differs from its signed intent hash %',
            NEW.txid, intent_hash
            USING ERRCODE = '23514';
    END IF;

    -- Bitcoin has no token standard. A withdrawal of anything else on this chain
    -- is a provisioning error, and signing it would move a quantity of something
    -- that does not exist here.
    SELECT withdrawal.chain_asset_id INTO withdrawal_asset
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'Bitcoin transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard INTO asset_standard
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Bitcoin transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;
    IF asset_standard <> 'native' THEN
        RAISE EXCEPTION 'Bitcoin withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    SELECT reservation.blockchain_id, reservation.project_id, reservation.withdrawal_id,
           reservation.purpose, reservation.status, reservation.input_count,
           reservation.reserved_amount_sat
      INTO reservation_network, reservation_project, reservation_withdrawal,
           reservation_purpose, reservation_status, reservation_inputs,
           reservation_amount
      FROM public.bitcoin_utxo_reservations AS reservation
     WHERE reservation.id = NEW.reservation_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Bitcoin transaction intent references a reservation that does not exist'
            USING ERRCODE = '23503';
    END IF;
    -- Signing against a reservation that is not active means signing against
    -- coins this system no longer holds: either they were handed back to the
    -- selectable set, or they are already spent by something else.
    IF reservation_status <> 'active' THEN
        RAISE EXCEPTION 'Bitcoin transaction intent cannot use a % reservation', reservation_status
            USING ERRCODE = '23514';
    END IF;
    IF reservation_network IS DISTINCT FROM NEW.blockchain_id OR
       reservation_project IS DISTINCT FROM NEW.project_id THEN
        RAISE EXCEPTION 'Bitcoin transaction intent and its reservation are on different networks'
            USING ERRCODE = '23514';
    END IF;
    IF reservation_purpose <> 'withdrawal' OR
       reservation_withdrawal IS DISTINCT FROM NEW.withdrawal_id THEN
        RAISE EXCEPTION 'Bitcoin transaction intent must use its own withdrawal''s reservation'
            USING ERRCODE = '23514';
    END IF;
    -- THE POINT OF THE WHOLE BINDING. The signed transaction must spend exactly
    -- the coins that were reserved, no more and no fewer. Spending fewer would
    -- leave coins held by a reservation whose totals describe a transaction
    -- nobody built; spending more would spend money this system never held.
    -- Neither would raise an error anywhere else.
    IF reservation_inputs IS DISTINCT FROM NEW.input_count OR
       reservation_amount IS DISTINCT FROM NEW.input_total_sat THEN
        RAISE EXCEPTION
            'Bitcoin transaction intent spends % sat over % inputs but its reservation holds % over %',
            NEW.input_total_sat, NEW.input_count, reservation_amount, reservation_inputs
            USING ERRCODE = '23514';
    END IF;

    -- THE SINGLE-SEND RULE, and it is Bitcoin's own.
    --
    -- A second intent for this withdrawal is safe only when it spends the same
    -- outpoints as the first: the chain then guarantees at most one of them can
    -- confirm. Because an intent is bound to a reservation and a withdrawal holds
    -- at most one active reservation, "same reservation" IS "same outpoints".
    --
    -- So a previous intent on a DIFFERENT reservation is refused unconditionally.
    -- There is no expiry arm here as there is for Tron, because a signed Bitcoin
    -- transaction never expires: its bytes stay valid for as long as its inputs
    -- are unspent, so no amount of waiting makes a second, disjoint transaction
    -- safe to sign.
    SELECT previous.signed_transaction_intent_id
      INTO conflicting_intent
      FROM public.bitcoin_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.reservation_id IS DISTINCT FROM NEW.reservation_id
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % over different coins; a signed Bitcoin transaction never expires, so its coins must be spent before another set may be signed',
            NEW.withdrawal_id, conflicting_intent
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_bitcoin_transaction_intent() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_evm_sweep_broadcast_attempt(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_evm_sweep_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_fence BIGINT;
    current_status TEXT;
    current_fence BIGINT;
    current_owner TEXT;
    current_lease_expires_at TIMESTAMPTZ;
    current_attempt_count INTEGER;
BEGIN
    IF NEW.status <> 'started' OR NEW.provider_reference IS NOT NULL OR
       NEW.safe_error_code IS NOT NULL OR NEW.completed_at IS NOT NULL OR
       NEW.safe_context IS DISTINCT FROM
           '{"exact_persisted_bytes":true,"phase":"prepared_no_send"}'::jsonb THEN
        RAISE EXCEPTION 'new EVM sweep attempt must start as exact persisted bytes with no send result'
            USING ERRCODE = '23514';
    END IF;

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
        IF NEW.attempt_number <> 1 THEN
            RAISE EXCEPTION 'initial EVM sweep broadcast attempt number must be one'
                USING ERRCODE = '23514';
        END IF;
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
        IF NEW.attempt_number <= 1 THEN
            RAISE EXCEPTION 'reconciliation EVM sweep attempt number must follow the initial attempt'
                USING ERRCODE = '23514';
        END IF;
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at,
               attempt_count
          INTO current_status, current_fence, current_owner,
               current_lease_expires_at, current_attempt_count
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
        IF NEW.attempt_number <> current_attempt_count + 1 OR
           NEW.attempt_number <> current_fence + 1 THEN
            RAISE EXCEPTION 'reconciliation EVM sweep attempt number must match its exact claim fence'
                USING ERRCODE = '40001';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_broadcast_attempt() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_evm_sweep_canonical_reorg_account_fence(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    case_status TEXT;
    case_asset UUID;
    account_status TEXT;
    account_reason TEXT;
BEGIN
    SELECT reorg.status, reorg.chain_asset_id
      INTO case_status, case_asset
      FROM public.evm_sweep_canonical_reorg_cases AS reorg
     WHERE reorg.id = NEW.case_id
       AND reorg.project_id = NEW.project_id
       AND reorg.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'EVM sweep reorg account fence requires an unresolved case'
            USING ERRCODE = '23514';
    END IF;
    -- The principal fence is the swept asset's account. The fee fence is the
    -- native asset's account, which on a token sweep is a different account.
    IF NEW.purpose = 'principal' AND NEW.chain_asset_id IS DISTINCT FROM case_asset THEN
        RAISE EXCEPTION 'EVM sweep reorg principal fence must hold the swept asset account'
            USING ERRCODE = '23514';
    END IF;

    SELECT account.status, account.status_reason_code
      INTO account_status, account_reason
      FROM public.project_asset_accounts AS account
     WHERE account.id = NEW.project_asset_account_id
       AND account.project_id = NEW.project_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'frozen' OR
       account_reason IS DISTINCT FROM 'evm_sweep_canonical_reorg' THEN
        RAISE EXCEPTION 'EVM sweep reorg account fence requires its matching fail-closed frozen account'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_evm_sweep_canonical_reorg_case(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_evm_sweep_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    execution_status TEXT;
    execution_source TEXT;
    execution_destination TEXT;
    execution_fee_reservation UUID;
    execution_asset UUID;
    link_transaction UUID;
    link_intent UUID;
    link_hash TEXT;
    transaction_state TEXT;
    transaction_hash TEXT;
    block_position BIGINT;
    block_hash TEXT;
    expected_generation BIGINT;
    audit_project UUID;
BEGIN
    IF NEW.status <> 'open' OR NEW.reappeared_at IS NOT NULL OR
       NEW.operator_attention_at IS NOT NULL OR NEW.resolved_at IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep canonical reorg case must start open'
            USING ERRCODE = '23514';
    END IF;

    -- The case is opened while the leg is still settled; the caller flips it to
    -- reorg_pending afterwards, inside the same transaction.
    SELECT execution.status, execution.source_address, execution.destination_address,
           execution.fee_reservation_id, execution.chain_asset_id
      INTO execution_status, execution_source, execution_destination,
           execution_fee_reservation, execution_asset
      FROM public.evm_sweep_leg_executions AS execution
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.project_id = NEW.project_id
       AND execution.blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR execution_status <> 'settled' THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case requires a settled leg execution'
            USING ERRCODE = '23514';
    END IF;
    IF execution_source IS DISTINCT FROM NEW.source_address OR
       execution_destination IS DISTINCT FROM NEW.destination_address OR
       execution_fee_reservation IS DISTINCT FROM NEW.fee_reservation_id OR
       execution_asset IS DISTINCT FROM NEW.chain_asset_id THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case must describe its own execution'
            USING ERRCODE = '23514';
    END IF;

    -- The orphaned transaction must be the exact one that settled this leg.
    SELECT link.chain_transaction_id, link.signed_transaction_intent_id, link.tx_hash
      INTO link_transaction, link_intent, link_hash
      FROM public.evm_sweep_transaction_links AS link
     WHERE link.id = NEW.transaction_link_id
       AND link.evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
       AND link.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR
       link_transaction IS DISTINCT FROM NEW.chain_transaction_id OR
       link_intent IS DISTINCT FROM NEW.signed_transaction_intent_id OR
       link_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case must cite its own settlement link'
            USING ERRCODE = '23514';
    END IF;

    SELECT transaction.state, transaction.tx_hash
      INTO transaction_state, transaction_hash
      FROM public.chain_transactions AS transaction
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND OR transaction_state <> 'reverted' OR
       transaction_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case requires its reverted canonical transaction'
            USING ERRCODE = '23514';
    END IF;

    -- Former inclusion is copied evidence, not a claim: it must match the block
    -- the transaction actually occupied.
    SELECT block.position, block.block_hash
      INTO block_position, block_hash
      FROM public.chain_blocks AS block
     WHERE block.id = NEW.former_inclusion_block_id
       AND block.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR block_hash IS DISTINCT FROM NEW.former_inclusion_block_hash THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case former inclusion block does not match'
            USING ERRCODE = '23514';
    END IF;

    SELECT coalesce(max(existing.generation), 0) + 1
      INTO expected_generation
      FROM public.evm_sweep_canonical_reorg_cases AS existing
     WHERE existing.evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id;
    IF NEW.generation <> expected_generation THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg generation must be % , got %',
            expected_generation, NEW.generation
            USING ERRCODE = '23514';
    END IF;

    IF NEW.audit_event_id IS NOT NULL THEN
        SELECT event.project_id INTO audit_project
          FROM public.audit_events AS event WHERE event.id = NEW.audit_event_id;
        IF NOT FOUND OR audit_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'EVM sweep canonical reorg audit event must belong to the case project'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_canonical_reorg_case() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_evm_sweep_fee_reservation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_evm_sweep_fee_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
DECLARE
    item_status TEXT;
    session_status TEXT;
    account_status TEXT;
    native_decimals INTEGER;
    expected_atomic NUMERIC;
    lane_address TEXT;
    lane_count INTEGER := 0;
    posted_balance NUMERIC;
    held_balance NUMERIC;
BEGIN
    IF NEW.status <> 'active' THEN
        RAISE EXCEPTION 'new EVM sweep fee reservation must be active'
            USING ERRCODE = '23514';
    END IF;

    SELECT item.status, session.status
      INTO item_status, session_status
      FROM public.evm_sweep_items AS item
      JOIN public.evm_sweep_sessions AS session ON session.id = item.session_id
     WHERE item.id = NEW.evm_sweep_item_id
       AND item.project_id = NEW.project_id
       AND item.blockchain_id = NEW.blockchain_id
     FOR SHARE OF item, session;
    IF NOT FOUND OR item_status NOT IN ('queued','reserved') OR
       session_status <> 'planned' THEN
        RAISE EXCEPTION 'EVM sweep fee reservation requires one planned active item'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.native_plan_id IS NOT NULL THEN
        SELECT plan.maximum_fee_atomic, asset.decimals
          INTO expected_atomic, native_decimals
          FROM public.evm_sweep_native_plans AS plan
          JOIN public.chain_assets AS asset
            ON asset.id = plan.chain_asset_id
           AND asset.blockchain_id = plan.blockchain_id
         WHERE plan.id = NEW.native_plan_id
           AND plan.evm_sweep_item_id = NEW.evm_sweep_item_id
           AND plan.blockchain_id = NEW.blockchain_id
           AND plan.chain_asset_id = NEW.native_chain_asset_id
           AND plan.plan_generation = NEW.plan_generation
           AND plan.outcome = 'native_transfer'
           AND asset.standard = 'native'
           AND asset.amount_model = 'atomic_integer'
           AND asset.decimals BETWEEN 0 AND 255
           AND NOT EXISTS (
               SELECT 1
                 FROM public.evm_sweep_native_plans AS newer
                WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                  AND newer.plan_generation > plan.plan_generation
           )
         FOR SHARE OF plan, asset;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep fee reservation native plan provenance is invalid'
                USING ERRCODE = '23514';
        END IF;
        FOR lane_address IN
            SELECT plan.source_address
              FROM public.evm_sweep_native_plans AS plan
             WHERE plan.id = NEW.native_plan_id
        LOOP
            lane_count := lane_count + 1;
            PERFORM public.acquire_evm_address_lane_lock(
                NEW.blockchain_id, lane_address
            );
            IF EXISTS (
                SELECT 1
                  FROM public.active_evm_address_lanes AS lane
                 WHERE lane.blockchain_id = NEW.blockchain_id
                   AND lane.address = lane_address
            ) THEN
                RAISE EXCEPTION 'EVM address lane is already active'
                    USING ERRCODE = '40001';
            END IF;
        END LOOP;
    ELSE
        SELECT plan.aggregate_maximum_fee_atomic, asset.decimals
          INTO expected_atomic, native_decimals
          FROM public.evm_sweep_erc20_plans AS plan
          JOIN public.chain_assets AS asset
            ON asset.id = plan.native_chain_asset_id
           AND asset.blockchain_id = plan.blockchain_id
         WHERE plan.id = NEW.erc20_plan_id
           AND plan.evm_sweep_item_id = NEW.evm_sweep_item_id
           AND plan.blockchain_id = NEW.blockchain_id
           AND plan.native_chain_asset_id = NEW.native_chain_asset_id
           AND plan.plan_generation = NEW.plan_generation
           AND plan.outcome = 'token_transfer'
           AND asset.standard = 'native'
           AND asset.amount_model = 'atomic_integer'
           AND asset.decimals BETWEEN 0 AND 255
           AND NOT EXISTS (
               SELECT 1
                 FROM public.evm_sweep_erc20_plans AS newer
                WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                  AND newer.plan_generation > plan.plan_generation
           )
         FOR SHARE OF plan, asset;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep fee reservation ERC-20 plan provenance is invalid'
                USING ERRCODE = '23514';
        END IF;
        FOR lane_address IN
            SELECT DISTINCT leg.from_address
              FROM public.evm_sweep_erc20_plan_legs AS leg
             WHERE leg.erc20_plan_id = NEW.erc20_plan_id
             ORDER BY leg.from_address
        LOOP
            lane_count := lane_count + 1;
            PERFORM public.acquire_evm_address_lane_lock(
                NEW.blockchain_id, lane_address
            );
            IF EXISTS (
                SELECT 1
                  FROM public.active_evm_address_lanes AS lane
                 WHERE lane.blockchain_id = NEW.blockchain_id
                   AND lane.address = lane_address
            ) THEN
                RAISE EXCEPTION 'EVM address lane is already active'
                    USING ERRCODE = '40001';
            END IF;
        END LOOP;
    END IF;

    IF lane_count = 0 OR
       NEW.amount * power(10::numeric, native_decimals) IS DISTINCT FROM expected_atomic OR
       NEW.raw_amount IS DISTINCT FROM NEW.amount::text THEN
        RAISE EXCEPTION 'EVM sweep fee reservation amount does not match exact plan maximum'
            USING ERRCODE = '23514';
    END IF;

    SELECT account.status
      INTO account_status
      FROM public.project_asset_accounts AS account
     WHERE account.id = NEW.project_asset_account_id
       AND account.project_id = NEW.project_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.native_chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'active' THEN
        RAISE EXCEPTION 'EVM sweep fee reservation requires an active native asset account'
            USING ERRCODE = '23514';
    END IF;

    SELECT COALESCE(SUM(
               CASE WHEN posting.direction = 'credit'
                    THEN posting.amount ELSE -posting.amount END
           ), 0)
      INTO posted_balance
      FROM public.project_asset_postings AS posting
     WHERE posting.project_asset_account_id = NEW.project_asset_account_id;
    SELECT COALESCE(SUM(hold.amount), 0)
      INTO held_balance
      FROM public.active_project_asset_holds AS hold
     WHERE hold.project_asset_account_id = NEW.project_asset_account_id;
    IF posted_balance - held_balance < NEW.amount THEN
        RAISE EXCEPTION 'insufficient confirmed project asset balance for reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_fee_reservation() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_evm_sweep_leg_execution(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_evm_sweep_leg_execution() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    current_session_status TEXT;
    current_item_status TEXT;
    current_reservation_status TEXT;
    current_plan_generation BIGINT;
    current_native_plan_id UUID;
    current_erc20_plan_id UUID;
    plan_source_address TEXT;
    plan_treasury_address TEXT;
    plan_leg_count INTEGER;
    top_up_leg_id UUID;
    settled_top_up_count INTEGER;
    leg_namespace TEXT;
    folds_case BOOLEAN;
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
               NEW.kind IN ('token_transfer','gas_top_up') AND
               current_native_plan_id IS NULL AND
               current_erc20_plan_id IS NOT DISTINCT FROM NEW.erc20_plan_id
           )
       ) THEN
        RAISE EXCEPTION 'EVM sweep leg execution must match its active exact reserved plan'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.kind IN ('token_transfer','gas_top_up') THEN
        -- The family decides whether addresses compare case-insensitively.
        -- Migration 33 case-folded BOTH sides, which is symmetric and so still
        -- matched -- but it made the comparison case-INSENSITIVE on base58check,
        -- where two addresses differing only in case are two different
        -- addresses. This pairing is what stops a token leg being signed by the
        -- treasury key and a top-up by the deposit key, so it must mean exactly
        -- what it says.
        SELECT runtime.namespace INTO leg_namespace
          FROM public.chain_runtime_identities AS runtime
         WHERE runtime.blockchain_id = NEW.blockchain_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep leg execution requires a runtime identity for the network'
                USING ERRCODE = '23503';
        END IF;
        IF leg_namespace = 'eip155' THEN
            folds_case := TRUE;
        ELSIF leg_namespace = 'tron' THEN
            folds_case := FALSE;
        ELSIF leg_namespace = 'solana' THEN
            folds_case := FALSE;
        ELSE
            RAISE EXCEPTION 'EVM sweep leg execution does not support namespace %', leg_namespace
                USING ERRCODE = '55000';
        END IF;

        SELECT plan.source_address, plan.treasury_address
          INTO plan_source_address, plan_treasury_address
          FROM public.evm_sweep_erc20_plans AS plan
         WHERE plan.id = NEW.erc20_plan_id
           AND plan.blockchain_id = NEW.blockchain_id
         FOR SHARE OF plan;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep leg execution references no ERC-20 plan'
                USING ERRCODE = '23503';
        END IF;

        -- The address pairing the dropped foreign key used to enforce, now
        -- branched by kind. A token transfer moves the token from the source
        -- to the treasury; a gas top-up moves native the other way.
        IF NEW.kind = 'token_transfer' AND (
               (CASE WHEN folds_case THEN lower(NEW.source_address)
                     ELSE NEW.source_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_source_address)
                     ELSE plan_source_address END) OR
               (CASE WHEN folds_case THEN lower(NEW.destination_address)
                     ELSE NEW.destination_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_treasury_address)
                     ELSE plan_treasury_address END)
           ) THEN
            RAISE EXCEPTION 'EVM sweep token transfer must run from the planned source to the planned treasury'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.kind = 'gas_top_up' AND (
               (CASE WHEN folds_case THEN lower(NEW.source_address)
                     ELSE NEW.source_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_treasury_address)
                     ELSE plan_treasury_address END) OR
               (CASE WHEN folds_case THEN lower(NEW.destination_address)
                     ELSE NEW.destination_address END)
                   IS DISTINCT FROM
               (CASE WHEN folds_case THEN lower(plan_source_address)
                     ELSE plan_source_address END)
           ) THEN
            RAISE EXCEPTION 'EVM sweep gas top-up must run from the planned treasury to the planned source'
                USING ERRCODE = '23514';
        END IF;

        SELECT count(*) INTO plan_leg_count
          FROM public.evm_sweep_erc20_plan_legs AS leg
         WHERE leg.erc20_plan_id = NEW.erc20_plan_id
           AND leg.blockchain_id = NEW.blockchain_id;

        -- A single-leg plan has no top-up, so a top-up execution against it
        -- would be funding nobody's shortfall. A Solana SPL plan is always
        -- single-leg: a Solana transaction names its fee payer separately from
        -- the accounts it acts on, so the treasury pays for a transfer the
        -- deposit wallet authorises in ONE transaction with two signatures, and
        -- there is nothing to top up.
        IF NEW.kind = 'gas_top_up' AND plan_leg_count <> 2 THEN
            RAISE EXCEPTION 'EVM sweep gas top-up requires a two-leg plan'
                USING ERRCODE = '23514';
        END IF;

        -- Ordering. The token transfer spends the gas the top-up delivers, so
        -- it may not be created until that top-up has actually landed and
        -- settled. Anything weaker sends a transaction the source cannot pay
        -- for: it reverts, the fee is spent, and nothing is swept.
        IF NEW.kind = 'token_transfer' AND plan_leg_count = 2 THEN
            SELECT leg.id INTO top_up_leg_id
              FROM public.evm_sweep_erc20_plan_legs AS leg
             WHERE leg.erc20_plan_id = NEW.erc20_plan_id
               AND leg.blockchain_id = NEW.blockchain_id
               AND leg.kind = 'gas_top_up';
            IF top_up_leg_id IS NULL THEN
                RAISE EXCEPTION 'EVM sweep two-leg plan is missing its gas top-up leg'
                    USING ERRCODE = '23514';
            END IF;
            SELECT count(*) INTO settled_top_up_count
              FROM public.evm_sweep_leg_executions AS top_up
             WHERE top_up.erc20_plan_leg_id = top_up_leg_id
               AND top_up.erc20_plan_id = NEW.erc20_plan_id
               AND top_up.blockchain_id = NEW.blockchain_id
               AND top_up.fee_reservation_id = NEW.fee_reservation_id
               AND top_up.status = 'settled';
            IF settled_top_up_count <> 1 THEN
                RAISE EXCEPTION 'EVM sweep token transfer requires its gas top-up to be settled first'
                    USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;

    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_leg_execution() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_evm_sweep_reconciliation_case(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_evm_sweep_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    current_execution_status TEXT;
    current_allocation_status TEXT;
    current_attempt_status TEXT;
    current_attempt_case_id UUID;
    current_attempt_number INTEGER;
BEGIN
    IF NEW.generation <> 1 OR NEW.status <> 'pending' OR
       NEW.max_attempts <> 20 OR
       NEW.attempt_count <> 0 OR NEW.next_attempt_at IS NULL OR
       NEW.last_attempt_at IS NOT NULL OR NEW.lease_owner IS NOT NULL OR
       NEW.lease_acquired_at IS NOT NULL OR NEW.lease_expires_at IS NOT NULL OR
       NEW.lease_fencing_token <> 0 OR NEW.last_safe_error_code IS NOT NULL OR
       NEW.last_error_at IS NOT NULL OR NEW.attention_reason_code IS NOT NULL OR
       NEW.attention_requested_at IS NOT NULL OR
       NEW.resolution_code IS NOT NULL OR NEW.resolution_actor_id IS NOT NULL OR
       NEW.resolved_at IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep reconciliation case must start pending and unowned'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.status, allocation.status, attempt.status,
           attempt.reconciliation_case_id, attempt.attempt_number
      INTO current_execution_status, current_allocation_status,
           current_attempt_status, current_attempt_case_id,
           current_attempt_number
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
       current_attempt_status NOT IN ('rejected','ambiguous') OR
       current_attempt_case_id IS NOT NULL OR current_attempt_number <> 1 THEN
        RAISE EXCEPTION 'new EVM sweep reconciliation case requires one terminal uncertain exact signed attempt'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_reconciliation_case() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_evm_sweep_signed_intent(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_evm_sweep_signed_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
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
    ELSIF NEW.protocol = 'solana' THEN
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'a Solana sweep intent must not carry an account nonce'
                USING ERRCODE = '23514';
        END IF;
        -- The recent blockhash is the replay fence AND the expiry clock. The
        -- last valid block height is what makes non-inclusion PROVABLE rather
        -- than merely unobserved, which is the only evidence that can release a
        -- fee hold without a node round trip.
        IF NEW.protocol_identity ->> 'recent_blockhash' IS NULL OR
           NEW.protocol_identity ->> 'last_valid_block_height' IS NULL THEN
            RAISE EXCEPTION 'a Solana sweep intent must pin its recent blockhash and last valid block height'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.protocol = 'xrpl' THEN
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'an XRPL sweep intent must not carry an account nonce'
                USING ERRCODE = '23514';
        END IF;
        -- BOTH, and neither alone is enough. The account sequence is what makes
        -- two signings mutually exclusive on chain; the last ledger sequence is
        -- what makes a non-inclusion provable. An intent missing the first could
        -- be included twice at different sequences; one missing the second could
        -- never release its fee hold.
        IF NEW.protocol_identity ->> 'account_sequence' IS NULL OR
           NEW.protocol_identity ->> 'last_ledger_sequence' IS NULL THEN
            RAISE EXCEPTION 'an XRPL sweep intent must pin its account sequence and last ledger sequence'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported sweep intent protocol %', NEW.protocol
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_signed_intent() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_evm_sweep_transaction_link(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_evm_sweep_transaction_link() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_hash TEXT;
    execution_source TEXT;
    execution_destination TEXT;
    execution_status TEXT;
    transaction_hash TEXT;
    transaction_state TEXT;
BEGIN
    SELECT intent.tx_hash
      INTO intent_hash
      FROM public.evm_sweep_signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
       AND intent.evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
       AND intent.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR intent_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'EVM sweep transaction link must match its immutable signed intent hash'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.source_address, execution.destination_address, execution.status
      INTO execution_source, execution_destination, execution_status
      FROM public.evm_sweep_leg_executions AS execution
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.project_id = NEW.project_id
       AND execution.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND OR
       execution_source IS DISTINCT FROM NEW.source_address OR
       execution_destination IS DISTINCT FROM NEW.destination_address THEN
        RAISE EXCEPTION 'EVM sweep transaction link must match its execution addresses'
            USING ERRCODE = '23514';
    END IF;
    IF execution_status <> 'broadcast' THEN
        RAISE EXCEPTION 'only a broadcast EVM sweep execution can be linked, got %', execution_status
            USING ERRCODE = '40001';
    END IF;

    SELECT transaction.tx_hash, transaction.state
      INTO transaction_hash, transaction_state
      FROM public.chain_transactions AS transaction
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND OR transaction_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'EVM sweep transaction link must reference the same canonical transaction hash'
            USING ERRCODE = '23514';
    END IF;
    IF transaction_state NOT IN ('detected','confirming','confirmed') THEN
        RAISE EXCEPTION 'EVM sweep transaction link requires a canonical transaction, got %', transaction_state
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_evm_sweep_transaction_link() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_outbound_broadcast_attempt(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_outbound_broadcast_attempt() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    current_status VARCHAR(32);
    current_fence BIGINT;
    current_owner VARCHAR(255);
    current_lease_expires_at TIMESTAMPTZ;
    intent_fence BIGINT;
BEGIN
    SELECT withdrawal_fencing_token
      INTO intent_fence
      FROM signed_transaction_intents
     WHERE id = NEW.signed_transaction_intent_id
       AND withdrawal_id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR intent_fence IS DISTINCT FROM NEW.withdrawal_fencing_token THEN
        RAISE EXCEPTION 'broadcast attempt fencing token must match its immutable signed intent'
            USING ERRCODE = '40001';
    END IF;

    IF NEW.reconciliation_case_id IS NULL AND
       NEW.reconciliation_fencing_token IS NULL THEN
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO current_status, current_fence, current_owner, current_lease_expires_at
          FROM withdrawals
         WHERE id = NEW.withdrawal_id
           AND blockchain_id = NEW.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR current_status <> 'signing' OR
           current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
           current_owner IS DISTINCT FROM NEW.worker_id OR
           current_lease_expires_at IS NULL OR
           current_lease_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'broadcast attempt was created by a stale, expired, or non-signing worker'
                USING ERRCODE = '40001';
        END IF;
    ELSIF NEW.reconciliation_case_id IS NOT NULL AND
          NEW.reconciliation_fencing_token IS NOT NULL THEN
        SELECT status, lease_fencing_token, lease_owner, lease_expires_at
          INTO current_status, current_fence, current_owner, current_lease_expires_at
          FROM outbound_reconciliation_cases
         WHERE id = NEW.reconciliation_case_id
           AND signed_transaction_intent_id = NEW.signed_transaction_intent_id
           AND withdrawal_id = NEW.withdrawal_id
           AND blockchain_id = NEW.blockchain_id
         FOR UPDATE;
        IF NOT FOUND OR current_status <> 'running' OR
           current_fence IS DISTINCT FROM NEW.reconciliation_fencing_token OR
           current_owner IS DISTINCT FROM NEW.worker_id OR
           current_lease_expires_at IS NULL OR
           current_lease_expires_at <= clock_timestamp() THEN
            RAISE EXCEPTION 'broadcast attempt was created by a stale, expired, or non-running reconciliation worker'
                USING ERRCODE = '40001';
        END IF;
    ELSE
        RAISE EXCEPTION 'broadcast attempt reconciliation ownership must be wholly null or wholly present'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_outbound_broadcast_attempt() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_outbound_canonical_reorg_account_fence(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_outbound_canonical_reorg_account_fence() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    case_status VARCHAR(32);
    case_withdrawal UUID;
    case_generation BIGINT;
    account_status VARCHAR(16);
    account_reason VARCHAR(100);
BEGIN
    SELECT reorg.status, reorg.withdrawal_id, intent.signing_generation
      INTO case_status, case_withdrawal, case_generation
      FROM outbound_canonical_reorg_cases reorg
      JOIN signed_transaction_intents intent
        ON intent.id = reorg.signed_transaction_intent_id
     WHERE reorg.id = NEW.case_id
       AND reorg.project_id = NEW.project_id
       AND reorg.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'account fence requires an unresolved canonical reorg case'
            USING ERRCODE = '23514';
    END IF;

    SELECT account.status, account.status_reason_code
      INTO account_status, account_reason
      FROM project_asset_accounts account
     WHERE account.id = NEW.project_asset_account_id
       AND account.project_id = NEW.project_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'frozen' OR
       account_reason IS DISTINCT FROM 'outbound_canonical_reorg' THEN
        RAISE EXCEPTION 'canonical reorg account fence requires its matching fail-closed frozen account'
            USING ERRCODE = '23514';
    END IF;

    -- The generation is the whole point. An earlier attempt's hold sits on the
    -- same account with the same purpose and was RELEASED without ever paying
    -- for this transaction; fencing against it would say this case owns money it
    -- never spent.
    IF NOT EXISTS (
        SELECT 1
          FROM withdrawal_reservations reservation
         WHERE reservation.withdrawal_id = case_withdrawal
           AND reservation.generation = case_generation
           AND reservation.project_asset_account_id = NEW.project_asset_account_id
           AND reservation.project_id = NEW.project_id
           AND reservation.blockchain_id = NEW.blockchain_id
           AND reservation.chain_asset_id = NEW.chain_asset_id
           AND reservation.purpose = NEW.purpose
    ) THEN
        RAISE EXCEPTION 'canonical reorg account fence must own a withdrawal reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_outbound_canonical_reorg_account_fence() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_outbound_canonical_reorg_case(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_outbound_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    withdrawal_status VARCHAR(16);
    withdrawal_transaction_id UUID;
    withdrawal_tx_hash TEXT;
    transaction_hash TEXT;
    transaction_state VARCHAR(16);
    intent_protocol VARCHAR(16);
    intent_tx_hash TEXT;
    intent_nonce_id UUID;
    block_position BIGINT;
    block_hash TEXT;
    audit_project UUID;
    expected_generation BIGINT;
    duplicate_case outbound_canonical_reorg_cases%ROWTYPE;
BEGIN
    IF NEW.status <> 'open' OR NEW.reappeared_at IS NOT NULL OR
       NEW.operator_attention_at IS NOT NULL OR NEW.resolved_at IS NOT NULL THEN
        RAISE EXCEPTION 'new outbound canonical reorg case must start open'
            USING ERRCODE = '23514';
    END IF;

    SELECT withdrawal.status, withdrawal.chain_transaction_id, withdrawal.tx_hash
      INTO withdrawal_status, withdrawal_transaction_id, withdrawal_tx_hash
      FROM withdrawals withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id
       AND withdrawal.project_id = NEW.project_id
       AND withdrawal.blockchain_id = NEW.blockchain_id
       AND withdrawal.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR withdrawal_status IS DISTINCT FROM NEW.former_withdrawal_status OR
       withdrawal_tx_hash IS DISTINCT FROM NEW.tx_hash OR NOT (
           withdrawal_transaction_id IS NOT DISTINCT FROM NEW.chain_transaction_id OR
           (NEW.former_withdrawal_status = 'broadcast' AND withdrawal_transaction_id IS NULL)
       ) THEN
        RAISE EXCEPTION 'canonical reorg case must preserve the exact linked withdrawal evidence'
            USING ERRCODE = '23514';
    END IF;

    SELECT transaction.tx_hash, transaction.state
      INTO transaction_hash, transaction_state
      FROM chain_transactions transaction
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR transaction_hash IS DISTINCT FROM NEW.tx_hash OR transaction_state <> 'reverted' THEN
        RAISE EXCEPTION 'canonical reorg case requires its exact reverted chain transaction'
            USING ERRCODE = '23514';
    END IF;

    -- The protocol is read but not tested against a literal. The nonce comparison
    -- below carries the family rule already: the intent table CHECKs that an
    -- allocation exists exactly on 'evm', so equality with the intent's own value
    -- admits an EVM case only with its allocation and a non-EVM case only with
    -- NULL. Naming 'evm' here as well is what kept every other protocol out.
    SELECT intent.protocol, intent.tx_hash, intent.evm_nonce_allocation_id
      INTO intent_protocol, intent_tx_hash, intent_nonce_id
      FROM signed_transaction_intents intent
     WHERE intent.id = NEW.signed_transaction_intent_id
       AND intent.withdrawal_id = NEW.withdrawal_id
       AND intent.project_id = NEW.project_id
       AND intent.blockchain_id = NEW.blockchain_id
       AND intent.chain_asset_id = NEW.chain_asset_id;
    IF NOT FOUND OR intent_tx_hash IS DISTINCT FROM NEW.tx_hash OR
       intent_nonce_id IS DISTINCT FROM NEW.evm_nonce_allocation_id THEN
        RAISE EXCEPTION
            'canonical reorg case requires the exact signed % intent and its nonce evidence',
            COALESCE(intent_protocol, 'unknown')
            USING ERRCODE = '23514';
    END IF;

    IF NEW.evm_nonce_allocation_id IS NOT NULL AND NOT EXISTS (
        SELECT 1
          FROM evm_nonce_allocations allocation
         WHERE allocation.id = NEW.evm_nonce_allocation_id
           AND allocation.withdrawal_id = NEW.withdrawal_id
           AND allocation.blockchain_id = NEW.blockchain_id
    ) THEN
        RAISE EXCEPTION 'canonical reorg nonce evidence does not match the withdrawal'
            USING ERRCODE = '23514';
    END IF;

    SELECT block.position, block.block_hash
      INTO block_position, block_hash
      FROM chain_blocks block
     WHERE block.id = NEW.former_inclusion_block_id
       AND block.blockchain_id = NEW.blockchain_id
       AND block.status IN ('canonical', 'orphaned');
    IF NOT FOUND OR block_position IS DISTINCT FROM NEW.former_inclusion_position OR
       block_hash IS DISTINCT FROM NEW.former_inclusion_block_hash THEN
        RAISE EXCEPTION 'canonical reorg former inclusion coordinates do not match the retained block'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.audit_event_id IS NOT NULL THEN
        SELECT audit.project_id INTO audit_project
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND OR audit_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'canonical reorg audit event must belong to the withdrawal project'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT * INTO duplicate_case
      FROM outbound_canonical_reorg_cases existing
     WHERE existing.withdrawal_id = NEW.withdrawal_id
       AND existing.generation = NEW.generation;
    IF FOUND THEN
        IF duplicate_case.project_id IS DISTINCT FROM NEW.project_id OR
           duplicate_case.blockchain_id IS DISTINCT FROM NEW.blockchain_id OR
           duplicate_case.chain_asset_id IS DISTINCT FROM NEW.chain_asset_id OR
           duplicate_case.chain_transaction_id IS DISTINCT FROM NEW.chain_transaction_id OR
           duplicate_case.signed_transaction_intent_id IS DISTINCT FROM NEW.signed_transaction_intent_id OR
           duplicate_case.evm_nonce_allocation_id IS DISTINCT FROM NEW.evm_nonce_allocation_id OR
           duplicate_case.generation IS DISTINCT FROM NEW.generation OR
           duplicate_case.tx_hash IS DISTINCT FROM NEW.tx_hash OR
           duplicate_case.former_withdrawal_status IS DISTINCT FROM NEW.former_withdrawal_status OR
           duplicate_case.former_transaction_state IS DISTINCT FROM NEW.former_transaction_state OR
           duplicate_case.former_inclusion_block_id IS DISTINCT FROM NEW.former_inclusion_block_id OR
           duplicate_case.former_inclusion_position IS DISTINCT FROM NEW.former_inclusion_position OR
           duplicate_case.reason_code IS DISTINCT FROM NEW.reason_code THEN
            RAISE EXCEPTION 'canonical reorg generation replay conflicts with different evidence'
                USING ERRCODE = '23505';
        END IF;
        RETURN NEW;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_cases existing
         WHERE existing.withdrawal_id = NEW.withdrawal_id
           AND existing.status <> 'resolved'
    ) THEN
        RAISE EXCEPTION 'withdrawal already has an unresolved canonical reorg case'
            USING ERRCODE = '55000';
    END IF;

    SELECT COALESCE(MAX(existing.generation), 0) + 1
      INTO expected_generation
      FROM outbound_canonical_reorg_cases existing
     WHERE existing.withdrawal_id = NEW.withdrawal_id;
    IF NEW.generation IS DISTINCT FROM expected_generation THEN
        RAISE EXCEPTION 'canonical reorg generation must increment exactly once'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_outbound_canonical_reorg_case() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_outbound_canonical_reorg_posting_link(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_outbound_canonical_reorg_posting_link() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    case_status VARCHAR(32);
    case_withdrawal UUID;
    case_project UUID;
    case_blockchain UUID;
    posting_project UUID;
    posting_blockchain UUID;
    posting_account UUID;
    posting_direction VARCHAR(8);
    posting_role VARCHAR(32);
    posting_source VARCHAR(32);
    reversed_posting_id UUID;
    original_withdrawal UUID;
    original_account UUID;
    original_role VARCHAR(32);
BEGIN
    SELECT reorg.status, reorg.withdrawal_id, reorg.project_id, reorg.blockchain_id
      INTO case_status, case_withdrawal, case_project, case_blockchain
      FROM outbound_canonical_reorg_cases reorg
     WHERE reorg.id = NEW.case_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'posting link requires an unresolved canonical reorg case'
            USING ERRCODE = '23514';
    END IF;

    SELECT posting.project_id, posting.blockchain_id, posting.project_asset_account_id,
           posting.direction, posting.role, posting.source_type, posting.reverses_posting_id
      INTO posting_project, posting_blockchain, posting_account,
           posting_direction, posting_role, posting_source, reversed_posting_id
      FROM project_asset_postings posting
     WHERE posting.id = NEW.posting_id;
    IF NOT FOUND OR posting_project IS DISTINCT FROM case_project OR
       posting_blockchain IS DISTINCT FROM case_blockchain OR
       posting_role <> 'reversal' OR posting_source <> 'reversal' OR
       reversed_posting_id IS NULL THEN
        RAISE EXCEPTION 'canonical reorg posting link requires a matching append-only reversal posting'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.role = 'orphan_reversal' THEN
        IF case_status <> 'open' OR posting_direction <> 'credit' THEN
            RAISE EXCEPTION 'orphan reversal link requires an open case and an exact credit reversal'
                USING ERRCODE = '23514';
        END IF;
        WITH RECURSIVE posting_chain AS (
            SELECT posting.id, posting.reverses_posting_id, posting.withdrawal_id,
                   posting.project_asset_account_id, posting.project_id,
                   posting.blockchain_id, posting.role, posting.source_type
              FROM project_asset_postings posting
             WHERE posting.id = reversed_posting_id
            UNION ALL
            SELECT parent.id, parent.reverses_posting_id, parent.withdrawal_id,
                   parent.project_asset_account_id, parent.project_id,
                   parent.blockchain_id, parent.role, parent.source_type
              FROM project_asset_postings parent
              JOIN posting_chain child ON child.reverses_posting_id = parent.id
        )
        SELECT root.withdrawal_id, root.project_asset_account_id, root.role
          INTO original_withdrawal, original_account, original_role
          FROM posting_chain root
         WHERE root.reverses_posting_id IS NULL
           AND root.source_type = 'withdrawal_settlement'
           AND root.role IN ('principal', 'network_fee', 'rent')
           AND root.project_id = case_project
           AND root.blockchain_id = case_blockchain;
        -- 'rent' is the POSTING's word for what the reservation called
        -- 'account_rent'. Migration 59 chose both spellings independently and
        -- both are enforced by CHECKs of their own, so the fence lookup
        -- translates rather than assuming they agree.
        IF NOT FOUND OR original_withdrawal IS DISTINCT FROM case_withdrawal OR
           original_account IS DISTINCT FROM posting_account OR NOT EXISTS (
               SELECT 1
                 FROM outbound_canonical_reorg_account_fences fence
                WHERE fence.case_id = NEW.case_id
                  AND fence.project_asset_account_id = posting_account
                  AND fence.purpose = CASE original_role
                                        WHEN 'rent' THEN 'account_rent'
                                        ELSE original_role
                                      END
           ) THEN
            RAISE EXCEPTION 'orphan reversal must invert this withdrawal settlement on its fenced account'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        IF case_status <> 'reappeared' OR posting_direction <> 'debit' OR NOT EXISTS (
            SELECT 1
              FROM outbound_canonical_reorg_posting_links orphan_link
             WHERE orphan_link.case_id = NEW.case_id
               AND orphan_link.posting_id = reversed_posting_id
               AND orphan_link.role = 'orphan_reversal'
        ) THEN
            RAISE EXCEPTION 'reappearance re-debit must reverse this case''s exact orphan reversal'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_outbound_canonical_reorg_posting_link() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_outbound_reconciliation_case(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_outbound_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    intent_project UUID;
BEGIN
    IF NEW.status <> 'pending' OR NEW.attempt_count <> 0 OR NEW.lease_fencing_token <> 0 THEN
        RAISE EXCEPTION 'new outbound reconciliation case must start pending and unclaimed'
            USING ERRCODE = '23514';
    END IF;
    SELECT project_id
      INTO intent_project
      FROM signed_transaction_intents
     WHERE id = NEW.signed_transaction_intent_id
       AND withdrawal_id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR intent_project IS DISTINCT FROM NEW.project_id THEN
        RAISE EXCEPTION 'outbound reconciliation project must match signed transaction intent'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_outbound_reconciliation_case() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_solana_sweep_transaction_intent(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_solana_sweep_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_hash TEXT;
    intent_protocol TEXT;
    intent_blockhash TEXT;
    intent_horizon TEXT;
BEGIN
    SELECT intent.tx_hash, intent.protocol,
           intent.protocol_identity ->> 'recent_blockhash',
           intent.protocol_identity ->> 'last_valid_block_height'
      INTO intent_hash, intent_protocol, intent_blockhash, intent_horizon
      FROM public.evm_sweep_signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'a Solana sweep intent record requires its signed intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'solana' THEN
        RAISE EXCEPTION 'a Solana sweep intent record cannot describe a % intent',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_hash IS DISTINCT FROM NEW.transaction_hash THEN
        RAISE EXCEPTION 'a Solana sweep intent record must carry its signed intent hash'
            USING ERRCODE = '23514';
    END IF;
    -- The two copies of the replay fence must agree. They are written by one
    -- statement pair from one signed transaction, so a disagreement means a bug
    -- rather than a race — and the consequence of letting it through is that the
    -- no-send proof fires against a window the signed bytes do not have.
    IF intent_blockhash IS DISTINCT FROM NEW.recent_blockhash THEN
        RAISE EXCEPTION 'a Solana sweep intent record must carry its signed blockhash'
            USING ERRCODE = '23514';
    END IF;
    IF intent_horizon IS DISTINCT FROM NEW.last_valid_block_height::text THEN
        RAISE EXCEPTION 'a Solana sweep intent record must carry its signed blockhash horizon'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_solana_sweep_transaction_intent() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_solana_transaction_intent(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_solana_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_project UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    withdrawal_asset UUID;
    asset_standard TEXT;
    asset_mint TEXT;
    live_intent UUID;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.project_id,
           intent.blockchain_id, intent.chain_asset_id
      INTO intent_protocol, intent_withdrawal, intent_project,
           intent_blockchain, intent_asset
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Solana transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'solana' THEN
        RAISE EXCEPTION 'Solana transaction intent must describe a solana protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_project IS DISTINCT FROM NEW.project_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Solana transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;

    SELECT withdrawal.chain_asset_id INTO withdrawal_asset
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'Solana transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard, asset.identity ->> 'mint'
      INTO asset_standard, asset_mint
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Solana transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;

    -- The asset decides the shape, and the shape is not the signer's to choose.
    -- A native withdrawal signed as a token transfer would move a token the
    -- ledger is holding SOL against, and the reverse moves SOL against a token
    -- hold. Both settle, and both settle the wrong account.
    IF asset_standard = 'native' THEN
        IF NEW.amount_lamports IS NULL THEN
            RAISE EXCEPTION 'a native Solana intent must carry a lamport amount'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'solana_spl' THEN
        IF NEW.token_mint IS NULL THEN
            RAISE EXCEPTION 'an SPL Solana intent must carry its mint'
                USING ERRCODE = '23514';
        END IF;
        -- Compared EXACTLY. A mint is base58 and case significant, and the
        -- allowlisted identity is the only spelling the decoder will ever match,
        -- so an intent naming a different one describes a transfer this system
        -- would never see land.
        IF asset_mint IS NULL OR NEW.token_mint <> asset_mint THEN
            RAISE EXCEPTION
                'Solana intent mint % is not the withdrawal asset''s mint', NEW.token_mint
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'Solana withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- THE SINGLE-SEND RULE, and it is Tron's rather than EVM's.
    --
    -- Solana has no nonce. Two signings commit to different blockhashes and are
    -- two independently includable transactions — the cluster will happily accept
    -- both, and the withdrawal is paid twice. Nothing on chain prevents it, so
    -- this refusal is the only thing that does.
    --
    -- A second intent needs BOTH of the arms below to pass. The first is the
    -- CLOSED window: once the cluster's block height has passed the previous
    -- last_valid_block_height, its blockhash has aged out and no validator will
    -- ever accept it again, so re-signing is the only thing that can move the
    -- withdrawal — refusing after that would strand it forever.
    SELECT previous.signed_transaction_intent_id
      INTO live_intent
      FROM public.solana_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.last_valid_block_height >= NEW.signed_at_block_height
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % whose blockhash is still valid; wait for block height %',
            NEW.withdrawal_id, live_intent, NEW.signed_at_block_height
            USING ERRCODE = '55000';
    END IF;

    -- AND the closed window is not, by itself, permission to sign again.
    --
    -- A window closes whether the transaction was included or not, and this
    -- database learns which only when ingestion reaches the block. An expired
    -- intent that is already ON CHAIN has been paid; signing a second one pays
    -- the withdrawal twice, and no expiry check can see that. The recovery
    -- worker holds the same rule, but it holds it in a query it could be
    -- changed to skip — this is the one place a second payment cannot get past.
    SELECT landed_intent.id
      INTO live_intent
      FROM public.signed_transaction_intents AS landed_intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = landed_intent.blockchain_id
       AND landed.tx_hash = landed_intent.tx_hash
     WHERE landed_intent.withdrawal_id = NEW.withdrawal_id
       AND landed_intent.protocol = 'solana'
       AND landed.state <> 'reverted'
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % on chain; it cannot be signed again',
            NEW.withdrawal_id, live_intent
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_solana_transaction_intent() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_tron_sweep_transaction_intent(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_tron_sweep_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_hash TEXT;
    intent_protocol TEXT;
BEGIN
    SELECT intent.tx_hash, intent.protocol
      INTO intent_hash, intent_protocol
      FROM public.evm_sweep_signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'a Tron sweep intent record requires its signed intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'tron' THEN
        RAISE EXCEPTION 'a Tron sweep intent record cannot describe a % intent',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_hash IS DISTINCT FROM NEW.transaction_hash THEN
        RAISE EXCEPTION 'a Tron sweep intent record must carry its signed intent hash'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_tron_sweep_transaction_intent() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_tron_transaction_intent(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_tron_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_project UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    withdrawal_asset UUID;
    asset_standard TEXT;
    asset_contract TEXT;
    live_intent UUID;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.project_id,
           intent.blockchain_id, intent.chain_asset_id
      INTO intent_protocol, intent_withdrawal, intent_project,
           intent_blockchain, intent_asset
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Tron transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'tron' THEN
        RAISE EXCEPTION 'Tron transaction intent must describe a tron protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_project IS DISTINCT FROM NEW.project_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Tron transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;

    -- A native transfer carries no contract; a token transfer must name the
    -- exact contract of the withdrawal's own asset. Sending a different token
    -- than the one reserved would move value the ledger never held.
    SELECT withdrawal.chain_asset_id INTO withdrawal_asset
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'Tron transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard, asset.identity ->> 'contract_address'
      INTO asset_standard, asset_contract
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Tron transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;
    IF asset_standard = 'native' THEN
        IF NEW.contract_address IS NOT NULL THEN
            RAISE EXCEPTION 'native Tron transfer must not name a contract'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'tron_trc20' THEN
        IF NEW.contract_address IS DISTINCT FROM asset_contract THEN
            RAISE EXCEPTION 'Tron token transfer must name its own asset contract'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'Tron withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- The single-send rule, and the reason this table exists. A previous intent
    -- blocks a new signing unless it is provably dead. Three arms, each closing
    -- a different way a second signed transaction could join the first on chain:
    --
    --   1. its inclusion window is still open, so a node could still accept it;
    --   2. a send is in flight right now, so its outcome is not yet observed;
    --   3. it already reached the chain, whatever a node replied at the time.
    --
    -- An ambiguous or even accepted send that expired without ever appearing is
    -- deliberately NOT blocking: expiration is Tron's definitive proof that a
    -- transaction can no longer be included, and refusing to re-sign after it
    -- would strand the withdrawal forever.
    SELECT previous.signed_transaction_intent_id
      INTO live_intent
      FROM public.tron_transaction_intents AS previous
      JOIN public.signed_transaction_intents AS previous_intent
        ON previous_intent.id = previous.signed_transaction_intent_id
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.signed_transaction_intent_id <> NEW.signed_transaction_intent_id
       AND (
           previous.expiration > clock_timestamp() OR
           EXISTS (
               SELECT 1
                 FROM public.outbound_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id =
                      previous.signed_transaction_intent_id
                  AND attempt.status = 'started'
           ) OR
           EXISTS (
               SELECT 1
                 FROM public.chain_transactions AS landed
                WHERE landed.blockchain_id = previous_intent.blockchain_id
                  AND landed.tx_hash = previous_intent.tx_hash
                  AND landed.state <> 'reverted'
           )
       )
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'Tron withdrawal % already has a signed transaction that can still be included (%)',
            NEW.withdrawal_id, live_intent
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_tron_transaction_intent() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_webhook_delivery(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_webhook_delivery() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    event_project UUID;
    endpoint_status TEXT;
BEGIN
    IF NEW.status <> 'pending' OR NEW.attempt_count <> 0 OR
       NEW.next_attempt_at IS NULL OR NEW.lease_owner IS NOT NULL OR
       NEW.lease_fencing_token <> 0 OR NEW.delivered_at IS NOT NULL OR
       NEW.terminal_at IS NOT NULL THEN
        RAISE EXCEPTION 'new webhook delivery must start pending and unclaimed'
            USING ERRCODE = '23514';
    END IF;
    SELECT project_id INTO event_project
      FROM public.outbox_events WHERE id = NEW.outbox_event_id;
    IF NOT FOUND OR event_project IS DISTINCT FROM NEW.project_id THEN
        RAISE EXCEPTION 'webhook delivery must belong to its event project'
            USING ERRCODE = '23514';
    END IF;
    SELECT status INTO endpoint_status
      FROM public.webhook_endpoints
     WHERE id = NEW.webhook_endpoint_id AND project_id = NEW.project_id;
    IF NOT FOUND OR endpoint_status <> 'active' THEN
        RAISE EXCEPTION 'webhook delivery requires an active endpoint of the same project'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_webhook_delivery() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_withdrawal_reservation(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_withdrawal_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    account_status VARCHAR(16);
    withdrawal_status VARCHAR(16);
    withdrawal_asset UUID;
    withdrawal_amount NUMERIC;
    current_fence BIGINT;
    current_owner VARCHAR(255);
    current_lease_expires_at TIMESTAMPTZ;
    asset_standard VARCHAR(32);
    posted_balance NUMERIC;
    reserved_balance NUMERIC;
BEGIN
    IF NEW.status <> 'active' THEN
        RAISE EXCEPTION 'new withdrawal reservation must be active'
            USING ERRCODE = '23514';
    END IF;

    SELECT status, chain_asset_id, amount, lease_fencing_token, lease_owner,
           lease_expires_at
      INTO withdrawal_status, withdrawal_asset, withdrawal_amount, current_fence,
           current_owner, current_lease_expires_at
      FROM public.withdrawals
     WHERE id = NEW.withdrawal_id
       AND project_id = NEW.project_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR withdrawal_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_owner IS DISTINCT FROM NEW.reserved_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'withdrawal reservation was attempted by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT account.status
      INTO account_status
      FROM public.project_asset_accounts AS account
     WHERE account.id = NEW.project_asset_account_id
       AND account.project_id = NEW.project_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'active' THEN
        RAISE EXCEPTION 'withdrawal reservation requires an active matching project asset account'
            USING ERRCODE = '23514';
    END IF;

    PERFORM public.validate_outbound_exact_asset_amount(
        NEW.chain_asset_id, NEW.blockchain_id, NEW.amount, NEW.raw_amount
    );

    IF NEW.purpose = 'principal' THEN
        IF NEW.chain_asset_id IS DISTINCT FROM withdrawal_asset OR
           NEW.amount IS DISTINCT FROM withdrawal_amount THEN
            RAISE EXCEPTION 'principal reservation must exactly match withdrawal asset and amount'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT standard
          INTO asset_standard
          FROM public.chain_assets
         WHERE id = NEW.chain_asset_id
           AND blockchain_id = NEW.blockchain_id;
        IF asset_standard IS DISTINCT FROM 'native' THEN
            RAISE EXCEPTION 'network-fee reservation must use the network native asset'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT COALESCE(SUM(
               CASE WHEN posting.direction = 'credit'
                    THEN posting.amount ELSE -posting.amount END
           ), 0)
     INTO posted_balance
      FROM public.project_asset_postings AS posting
     WHERE posting.project_asset_account_id = NEW.project_asset_account_id;
    SELECT COALESCE(SUM(hold.amount), 0)
      INTO reserved_balance
      FROM public.active_project_asset_holds AS hold
     WHERE hold.project_asset_account_id = NEW.project_asset_account_id;
    IF posted_balance - reserved_balance < NEW.amount THEN
        RAISE EXCEPTION 'insufficient confirmed project asset balance for reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_withdrawal_reservation() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_xrpl_sweep_account_reserve(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_xrpl_sweep_account_reserve() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    observation_address TEXT;
    network_namespace TEXT;
BEGIN
    SELECT observation.source_address
      INTO observation_address
      FROM public.evm_sweep_balance_observations AS observation
     WHERE observation.id = NEW.balance_observation_id
       AND observation.evm_sweep_item_id = NEW.evm_sweep_item_id
       AND observation.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'an XRPL sweep reserve record requires its balance observation'
            USING ERRCODE = '23503';
    END IF;
    -- Compared EXACTLY. XRPL addresses are case-significant base58check, so
    -- folding either side would produce a string no valid address equals and the
    -- mismatch would go unnoticed until a plan was already committed.
    IF observation_address IS DISTINCT FROM NEW.account_address THEN
        RAISE EXCEPTION 'an XRPL sweep reserve record must describe its observation''s account'
            USING ERRCODE = '23514';
    END IF;

    SELECT runtime.namespace
      INTO network_namespace
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'an XRPL sweep reserve record requires a runtime identity for the network'
            USING ERRCODE = '23503';
    END IF;
    IF network_namespace <> 'xrpl' THEN
        RAISE EXCEPTION 'an XRPL sweep reserve record cannot describe a % network', network_namespace
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_xrpl_sweep_account_reserve() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_xrpl_sweep_transaction_intent(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_xrpl_sweep_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_hash TEXT;
    intent_protocol TEXT;
    intent_sequence TEXT;
    intent_last_ledger TEXT;
    intent_from TEXT;
BEGIN
    SELECT intent.tx_hash, intent.protocol,
           intent.protocol_identity ->> 'account_sequence',
           intent.protocol_identity ->> 'last_ledger_sequence',
           intent.protocol_identity ->> 'from_address'
      INTO intent_hash, intent_protocol, intent_sequence,
           intent_last_ledger, intent_from
      FROM public.evm_sweep_signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'an XRPL sweep intent record requires its signed intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'xrpl' THEN
        RAISE EXCEPTION 'an XRPL sweep intent record cannot describe a % intent',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_hash IS DISTINCT FROM NEW.transaction_hash THEN
        RAISE EXCEPTION 'an XRPL sweep intent record must carry its signed intent hash'
            USING ERRCODE = '23514';
    END IF;
    IF intent_from IS DISTINCT FROM NEW.source_address THEN
        RAISE EXCEPTION 'an XRPL sweep intent record must carry its signed source address'
            USING ERRCODE = '23514';
    END IF;
    -- Written by one statement pair from one signed transaction, so a
    -- disagreement means a bug rather than a race -- and the consequence of
    -- letting it through is that the no-send proof fires against a window the
    -- signed bytes do not have.
    IF intent_sequence IS DISTINCT FROM NEW.account_sequence::text THEN
        RAISE EXCEPTION 'an XRPL sweep intent record must carry its signed account sequence'
            USING ERRCODE = '23514';
    END IF;
    IF intent_last_ledger IS DISTINCT FROM NEW.last_ledger_sequence::text THEN
        RAISE EXCEPTION 'an XRPL sweep intent record must carry its signed last ledger sequence'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_xrpl_sweep_transaction_intent() OWNER TO fiatless_schema_owner;

--
-- Name: validate_new_xrpl_transaction_intent(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_new_xrpl_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_project UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    withdrawal_asset UUID;
    withdrawal_amount NUMERIC;
    asset_standard TEXT;
    asset_currency TEXT;
    asset_issuer TEXT;
    source_refusal TEXT;
    destination_refusal TEXT;
    spendable BIGINT;
    conflicting_intent UUID;
    conflicting_sequence BIGINT;
    conflicting_hash TEXT;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.project_id,
           intent.blockchain_id, intent.chain_asset_id
      INTO intent_protocol, intent_withdrawal, intent_project,
           intent_blockchain, intent_asset
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'xrpl' THEN
        RAISE EXCEPTION 'XRPL transaction intent must describe an xrpl protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_project IS DISTINCT FROM NEW.project_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'XRPL transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;

    SELECT withdrawal.chain_asset_id, withdrawal.amount
      INTO withdrawal_asset, withdrawal_amount
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'XRPL transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard,
           asset.identity ->> 'currency',
           asset.identity ->> 'issuer'
      INTO asset_standard, asset_currency, asset_issuer
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;

    IF asset_standard = 'native' THEN
        IF NEW.amount_drops IS NULL THEN
            RAISE EXCEPTION 'a native XRPL intent must carry a drops amount'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'xrpl_issued' THEN
        IF NEW.issued_value IS NULL THEN
            RAISE EXCEPTION 'an XRPL issued-currency intent must carry an issued amount'
                USING ERRCODE = '23514';
        END IF;
        -- The signed Amount object must name the asset the withdrawal is FOR.
        -- Two issuers' 'USD' are different money; a signature naming the wrong
        -- one would pay the customer in an asset nobody owes them, out of a
        -- balance this deployment never held.
        IF NEW.issued_currency IS DISTINCT FROM asset_currency OR
           NEW.issued_issuer IS DISTINCT FROM asset_issuer THEN
            RAISE EXCEPTION
                'XRPL issued intent signs %/% but the withdrawal is for %/%',
                NEW.issued_currency, NEW.issued_issuer, asset_currency, asset_issuer
                USING ERRCODE = '23514';
        END IF;
        IF NEW.issued_value IS DISTINCT FROM withdrawal_amount THEN
            RAISE EXCEPTION
                'XRPL issued intent signs % but the withdrawal is for %',
                NEW.issued_value, withdrawal_amount
                USING ERRCODE = '23514';
        END IF;

        -- Each refusal by name. An operator who has to provision a trust line
        -- has a different job from one who has to get authorized or raise a
        -- limit, and a single 'cannot pay' would tell them none of it.
        source_refusal := public.xrpl_trust_line_refusal(
            NEW.blockchain_id, NEW.source_address, withdrawal_asset,
            NEW.issued_value, 'send');
        IF source_refusal IS NOT NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % %',
                NEW.source_address, source_refusal
                USING ERRCODE = '55000';
        END IF;
        destination_refusal := public.xrpl_trust_line_refusal(
            NEW.blockchain_id, NEW.destination_address, withdrawal_asset,
            NEW.issued_value, 'receive');
        IF destination_refusal IS NOT NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: destination % %',
                NEW.destination_address, destination_refusal
                USING ERRCODE = '55000';
        END IF;

        -- The fee is XRP even when the payment is not, and it must come from
        -- OUTSIDE the account's reserve. An account whose whole balance is
        -- reserve holds a full IOU balance it cannot move at all.
        spendable := public.xrpl_account_spendable_drops(
            NEW.blockchain_id, NEW.source_address);
        IF spendable IS NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % has no observed XRP reserve state',
                NEW.source_address
                USING ERRCODE = '55000';
        END IF;
        IF spendable < NEW.fee_drops THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % has % spendable drops and the fee is %',
                NEW.source_address, spendable, NEW.fee_drops
                USING ERRCODE = '55000';
        END IF;
    ELSE
        RAISE EXCEPTION 'XRPL withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- THE SINGLE-SEND RULE. Unchanged from migration 44; see that file for why
    -- both halves of the proof are required.
    SELECT previous.signed_transaction_intent_id, previous.account_sequence
      INTO conflicting_intent, conflicting_sequence
      FROM public.xrpl_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.account_sequence IS DISTINCT FROM NEW.account_sequence
     LIMIT 1;
    IF FOUND AND NOT public.xrpl_signed_send_is_provably_absent(
            NEW.withdrawal_id, NEW.blockchain_id) THEN
        SELECT landed.tx_hash INTO conflicting_hash
          FROM public.signed_transaction_intents AS signed
          JOIN public.chain_transactions AS landed
            ON landed.blockchain_id = signed.blockchain_id
           AND landed.tx_hash = signed.tx_hash
         WHERE signed.withdrawal_id = NEW.withdrawal_id
           AND signed.blockchain_id = NEW.blockchain_id
           AND signed.protocol = 'xrpl'
         LIMIT 1;
        IF conflicting_hash IS NOT NULL THEN
            RAISE EXCEPTION
                'withdrawal % already has signed intent % at sequence % whose transaction % is on chain; that signing consumed its sequence and paying again would pay twice',
                NEW.withdrawal_id, conflicting_intent, conflicting_sequence,
                conflicting_hash
                USING ERRCODE = '55000';
        END IF;
        RAISE EXCEPTION
            'withdrawal % already has signed intent % at sequence % whose ledger window is still open as far as this deployment has ingested; reuse that sequence, or wait until the canonical lane has read past its LastLedgerSequence',
            NEW.withdrawal_id, conflicting_intent, conflicting_sequence
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_new_xrpl_transaction_intent() OWNER TO fiatless_schema_owner;

--
-- Name: validate_outbound_canonical_reorg_account_state(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_outbound_canonical_reorg_account_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    current_status VARCHAR(16);
    current_reason VARCHAR(100);
BEGIN
    SELECT status, status_reason_code
      INTO current_status, current_reason
      FROM project_asset_accounts
     WHERE id = NEW.id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN outbound_canonical_reorg_cases reorg ON reorg.id = fence.case_id
         WHERE fence.project_asset_account_id = NEW.id
           AND reorg.status <> 'resolved'
    ) AND (
        current_status <> 'frozen' OR
        current_reason IS DISTINCT FROM 'outbound_canonical_reorg'
    ) THEN
        RAISE EXCEPTION 'account with an unresolved canonical reorg owner must remain fail-closed frozen'
            USING ERRCODE = '55000';
    END IF;
    IF current_status = 'frozen' AND
       current_reason = 'outbound_canonical_reorg' AND NOT EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN outbound_canonical_reorg_cases reorg ON reorg.id = fence.case_id
         WHERE fence.project_asset_account_id = NEW.id
           AND reorg.status <> 'resolved'
    ) THEN
        RAISE EXCEPTION 'canonical reorg account freeze requires an unresolved ownership link'
            USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.validate_outbound_canonical_reorg_account_state() OWNER TO fiatless_schema_owner;

--
-- Name: validate_outbound_canonical_reorg_case_fences(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_outbound_canonical_reorg_case_fences() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    current_status VARCHAR(32);
    case_generation BIGINT;
BEGIN
    SELECT status INTO current_status
      FROM outbound_canonical_reorg_cases
     WHERE id = NEW.id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    SELECT intent.signing_generation INTO case_generation
      FROM signed_transaction_intents intent
     WHERE intent.id = NEW.signed_transaction_intent_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'canonical reorg case lost the signed intent it names'
            USING ERRCODE = '55000';
    END IF;

    IF current_status <> 'resolved' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM outbound_canonical_reorg_account_fences fence
             WHERE fence.case_id = NEW.id
        ) OR EXISTS (
            SELECT 1
              FROM withdrawal_reservations reservation
             WHERE reservation.withdrawal_id = NEW.withdrawal_id
               AND reservation.generation = case_generation
               AND NOT EXISTS (
                   SELECT 1
                     FROM outbound_canonical_reorg_account_fences fence
                    WHERE fence.case_id = NEW.id
                      AND fence.project_asset_account_id = reservation.project_asset_account_id
                      AND fence.purpose = reservation.purpose
               )
        ) THEN
            RAISE EXCEPTION 'unresolved canonical reorg case must fence every reservation account'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN project_asset_accounts account ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND (
               EXISTS (
                   SELECT 1
                     FROM outbound_canonical_reorg_cases owner
                     JOIN outbound_canonical_reorg_account_fences owner_fence
                       ON owner_fence.case_id = owner.id
                    WHERE owner_fence.project_asset_account_id = fence.project_asset_account_id
                      AND owner.status <> 'resolved'
               )
               AND (
                   account.status <> 'frozen' OR
                   account.status_reason_code IS DISTINCT FROM 'outbound_canonical_reorg'
               )
           )
    ) THEN
        RAISE EXCEPTION 'canonical reorg case account ownership and frozen state diverged'
            USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.validate_outbound_canonical_reorg_case_fences() OWNER TO fiatless_schema_owner;

--
-- Name: validate_outbound_exact_asset_amount(uuid, uuid, numeric, text); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_outbound_exact_asset_amount(checked_chain_asset_id uuid, checked_blockchain_id uuid, checked_amount numeric, checked_raw_amount text) RETURNS void
    LANGUAGE plpgsql
    AS $$
DECLARE
    configured_model VARCHAR(32);
    configured_decimals INTEGER;
    integer_part TEXT;
    fraction_part TEXT;
    significant_digits TEXT;
    first_nonzero INTEGER;
    adjusted_exponent INTEGER;
BEGIN
    SELECT amount_model, decimals
      INTO configured_model, configured_decimals
      FROM chain_assets
     WHERE id = checked_chain_asset_id
       AND blockchain_id = checked_blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'outbound amount asset does not belong to network'
            USING ERRCODE = '23503';
    END IF;
    IF checked_amount <= 0 OR checked_raw_amount IS DISTINCT FROM checked_amount::text THEN
        RAISE EXCEPTION 'outbound amount must be positive exact canonical NUMERIC text'
            USING ERRCODE = '23514';
    END IF;

    IF configured_model = 'atomic_integer' THEN
        IF trunc(checked_amount * power(10::numeric, configured_decimals))
           IS DISTINCT FROM checked_amount * power(10::numeric, configured_decimals) THEN
            RAISE EXCEPTION 'outbound amount exceeds asset decimal precision'
                USING ERRCODE = '23514';
        END IF;
    ELSIF configured_model = 'xrpl_decimal' THEN
        integer_part := split_part(checked_raw_amount, '.', 1);
        fraction_part := CASE
            WHEN strpos(checked_raw_amount, '.') > 0 THEN split_part(checked_raw_amount, '.', 2)
            ELSE ''
        END;
        significant_digits := regexp_replace(
            rtrim(integer_part || fraction_part, '0'), '^0+', ''
        );
        IF length(significant_digits) = 0 OR length(significant_digits) > 16 THEN
            RAISE EXCEPTION 'XRPL outbound amount exceeds canonical significant-digit range'
                USING ERRCODE = '23514';
        END IF;
        integer_part := ltrim(integer_part, '0');
        IF integer_part <> '' THEN
            adjusted_exponent := length(integer_part) - 1;
        ELSE
            first_nonzero := strpos(fraction_part, substr(significant_digits, 1, 1));
            adjusted_exponent := -first_nonzero;
        END IF;
        IF adjusted_exponent < -81 OR adjusted_exponent > 95 THEN
            RAISE EXCEPTION 'XRPL outbound amount exceeds canonical exponent range'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported outbound amount model %', configured_model
            USING ERRCODE = '23514';
    END IF;
END;
$$;


ALTER FUNCTION public.validate_outbound_exact_asset_amount(checked_chain_asset_id uuid, checked_blockchain_id uuid, checked_amount numeric, checked_raw_amount text) OWNER TO fiatless_schema_owner;

--
-- Name: validate_project_asset_posting_reference(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_project_asset_posting_reference() RETURNS trigger
    LANGUAGE plpgsql
    AS $_$
DECLARE
    referenced_amount NUMERIC;
    referenced_direction VARCHAR(8);
    referenced_project UUID;
    withdrawal_asset UUID;
    withdrawal_transaction_id UUID;
    withdrawal_status VARCHAR(16);
    withdrawal_failure_code VARCHAR(100);
    withdrawal_destination TEXT;
    withdrawal_asset_standard VARCHAR(32);
    withdrawal_asset_decimals INTEGER;
    transaction_fee NUMERIC;
    transaction_raw_fee TEXT;
    transaction_state VARCHAR(16);
    transaction_succeeded BOOLEAN;
    transaction_sender TEXT;
    transaction_chain_code TEXT;
    signer_main_address TEXT;
    native_decimals INTEGER;
    expected_purpose VARCHAR(16);
    network_namespace TEXT;
    fee_event_kind TEXT;
    folds_case BOOLEAN;
    sender_proved BOOLEAN;
BEGIN
    CASE NEW.source_type
    WHEN 'chain_effect' THEN
        SELECT effect.amount,
               CASE WHEN effect.amount > 0 THEN 'credit' ELSE 'debit' END
          INTO referenced_amount, referenced_direction
          FROM chain_effects effect
          JOIN chain_events event
            ON event.id = effect.event_id
           AND event.blockchain_id = effect.blockchain_id
         WHERE effect.id = NEW.chain_effect_id
           AND effect.blockchain_id = NEW.blockchain_id
           AND effect.chain_asset_id = NEW.chain_asset_id
           AND event.status = 'canonical'
           AND event.finality IN ('confirmed', 'finalized');
        IF NOT FOUND OR abs(referenced_amount) IS DISTINCT FROM NEW.amount OR
           referenced_direction IS DISTINCT FROM NEW.direction THEN
            RAISE EXCEPTION 'chain-effect posting must match one canonical confirmed exact effect'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'withdrawal_settlement' THEN
        SELECT withdrawal.amount,
               withdrawal.chain_asset_id,
               withdrawal.chain_transaction_id,
               withdrawal.status,
               withdrawal.failure_code,
               withdrawal.destination_address,
               withdrawal_asset_definition.standard,
               withdrawal_asset_definition.decimals,
               transaction.fee,
               transaction.raw_fee,
               transaction.state,
               transaction.succeeded,
               transaction.sender_address,
               chain.code,
               signer.main_address
          INTO referenced_amount,
               withdrawal_asset,
               withdrawal_transaction_id,
               withdrawal_status,
               withdrawal_failure_code,
               withdrawal_destination,
               withdrawal_asset_standard,
               withdrawal_asset_decimals,
               transaction_fee,
               transaction_raw_fee,
               transaction_state,
               transaction_succeeded,
               transaction_sender,
               transaction_chain_code,
               signer_main_address
          FROM withdrawals withdrawal
          JOIN chain_transactions transaction
            ON transaction.id = withdrawal.chain_transaction_id
           AND transaction.blockchain_id = withdrawal.blockchain_id
          JOIN blockchains blockchain ON blockchain.id = withdrawal.blockchain_id
          JOIN chains chain ON chain.id = blockchain.chain_id
          JOIN chain_assets withdrawal_asset_definition
            ON withdrawal_asset_definition.id = withdrawal.chain_asset_id
           AND withdrawal_asset_definition.blockchain_id = withdrawal.blockchain_id
          LEFT JOIN chain_signer_bindings signer
            ON signer.blockchain_id = withdrawal.blockchain_id
         WHERE withdrawal.id = NEW.withdrawal_id
           AND withdrawal.project_id = NEW.project_id
           AND withdrawal.blockchain_id = NEW.blockchain_id;
        IF NOT FOUND OR transaction_state <> 'confirmed' OR NEW.direction <> 'debit' THEN
            RAISE EXCEPTION 'withdrawal settlement requires one confirmed chain transaction debit'
                USING ERRCODE = '23514';
        END IF;
        IF NOT EXISTS (
            SELECT 1
              FROM project_chain_transaction_roles visibility
             WHERE visibility.project_id = NEW.project_id
               AND visibility.chain_transaction_id = withdrawal_transaction_id
               AND visibility.blockchain_id = NEW.blockchain_id
               AND visibility.role = 'withdrawal'
        ) THEN
            RAISE EXCEPTION 'withdrawal settlement requires project visibility with withdrawal role'
                USING ERRCODE = '23514';
        END IF;

        IF NEW.role = 'principal' THEN
            expected_purpose := 'principal';
            IF withdrawal_status <> 'confirmed' OR
               NEW.chain_asset_id IS DISTINCT FROM withdrawal_asset OR
               NEW.amount IS DISTINCT FROM referenced_amount THEN
                RAISE EXCEPTION 'withdrawal principal settlement must match one confirmed withdrawal asset and amount exactly'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_chain_code IN ('ethereum', 'bsc') OR
               transaction_chain_code ~ '^evm-[1-9][0-9]*$' THEN
                IF transaction_succeeded IS DISTINCT FROM TRUE OR
                   signer_main_address IS NULL OR
                   lower(transaction_sender) IS DISTINCT FROM lower(signer_main_address) OR
                   withdrawal_asset_standard NOT IN ('native', 'evm_erc20') THEN
                    RAISE EXCEPTION 'EVM principal settlement requires a successful bound-signer transaction'
                        USING ERRCODE = '23514';
                END IF;
                IF NOT EXISTS (
                    SELECT 1
                      FROM chain_events event
                     WHERE event.chain_transaction_id = withdrawal_transaction_id
                       AND event.blockchain_id = NEW.blockchain_id
                       AND event.status = 'canonical'
                       AND event.finality IN ('confirmed', 'finalized')
                       AND event.event_kind = CASE withdrawal_asset_standard
                           WHEN 'native' THEN 'evm_native_transfer'
                           ELSE 'evm_erc20_transfer'
                       END
                       AND EXISTS (
                           SELECT 1
                             FROM chain_effects debit_effect
                            WHERE debit_effect.event_id = event.id
                              AND debit_effect.blockchain_id = event.blockchain_id
                              AND debit_effect.chain_asset_id = withdrawal_asset
                              AND debit_effect.kind = 'balance_delta'
                              AND lower(debit_effect.address) = lower(signer_main_address)
                              AND debit_effect.amount = -referenced_amount
                              AND CASE
                                  WHEN debit_effect.raw_amount ~ '^-[1-9][0-9]*$' AND
                                       length(debit_effect.raw_amount) <= 79
                                  THEN debit_effect.raw_amount::numeric
                              END =
                                  -referenced_amount * power(10::numeric, withdrawal_asset_decimals)
                       )
                       AND EXISTS (
                           SELECT 1
                             FROM chain_effects credit_effect
                            WHERE credit_effect.event_id = event.id
                              AND credit_effect.blockchain_id = event.blockchain_id
                              AND credit_effect.chain_asset_id = withdrawal_asset
                              AND credit_effect.kind = 'balance_delta'
                              AND lower(credit_effect.address) = lower(withdrawal_destination)
                              AND credit_effect.amount = referenced_amount
                              AND CASE
                                  WHEN credit_effect.raw_amount ~ '^[1-9][0-9]*$' AND
                                       length(credit_effect.raw_amount) <= 78
                                  THEN credit_effect.raw_amount::numeric
                              END =
                                  referenced_amount * power(10::numeric, withdrawal_asset_decimals)
                       )
                ) THEN
                    RAISE EXCEPTION 'EVM principal settlement requires exact canonical paired transfer effects'
                        USING ERRCODE = '23514';
                END IF;
            END IF;
        ELSIF NEW.role = 'network_fee' THEN
            expected_purpose := 'network_fee';
            -- Resolve the network's FAMILY rather than refusing everything that
            -- is not EVM. The two legacy chain-code tests are kept so a network
            -- provisioned before runtime identities existed still settles.
            IF transaction_chain_code IN ('ethereum', 'bsc') OR
               transaction_chain_code ~ '^evm-[1-9][0-9]*$' THEN
                network_namespace := 'eip155';
            ELSE
                SELECT identity.namespace
                  INTO network_namespace
                  FROM public.chain_runtime_identities AS identity
                 WHERE identity.blockchain_id = NEW.blockchain_id
                   AND identity.activated_at <= clock_timestamp();
                IF NOT FOUND THEN
                    RAISE EXCEPTION
                        'withdrawal network-fee settlement requires a canonical runtime identity'
                        USING ERRCODE = '23514';
                END IF;
            END IF;

            -- Only EVM folds case. base58check and bech32 are case-significant,
            -- so lower() on them produces a string no valid address equals and the
            -- comparison below would match nothing -- refusing a correct
            -- settlement for a reason nobody could read off the error.
            folds_case := network_namespace = 'eip155';

            -- Which chains express a fee as its own EFFECT, and which cannot.
            --
            -- EVM, Tron and Solana each emit a <namespace>_transaction_fee event
            -- carrying a fee effect on the payer, so the exact-effect proof below
            -- applies and is worth keeping. Two chains have no such effect on a
            -- settled withdrawal, and neither omission is an oversight:
            --
            --   bip122  On a UTXO chain NO ADDRESS pays the fee. It is the
            --           difference between inputs and outputs and the miner takes
            --           it, so there is nobody to attribute an effect to.
            --   xrpl    A successful payment's sender delta is amount+fee as one
            --           balance change; a lone fee effect appears only on a
            --           tec-class FAILURE, which is not this path.
            --
            -- For those two the fee equality check further down is the whole
            -- proof, and it is a good one: it compares the posting against the fee
            -- the canonical scanner recorded on the transaction itself.
            fee_event_kind := CASE network_namespace
                WHEN 'eip155' THEN 'evm_transaction_fee'
                WHEN 'tron' THEN 'tron_transaction_fee'
                WHEN 'solana' THEN 'solana_transaction_fee'
                ELSE NULL
            END;

            -- WHO SENT IT, on a chain that may have no sender.
            --
            -- An account-model transaction names its sender, so proving the
            -- bound signer sent it is a string comparison. A UTXO transaction
            -- has N inputs and no single sender at all — the Bitcoin decoder
            -- leaves sender_address NULL deliberately, because inventing one
            -- would be a fiction — so that comparison can never succeed and
            -- every Bitcoin settlement would be refused.
            --
            -- What Bitcoin CAN prove is stronger: an immutable
            -- bitcoin_transaction_intents row says this system signed exactly
            -- this txid for exactly this withdrawal, and migration 42 ties that
            -- intent to the reservation whose outpoints the transaction spends.
            -- "We signed it" is a better fact than "the sender field matches".
            IF network_namespace = 'bip122' THEN
                sender_proved := EXISTS (
                    SELECT 1
                      FROM public.bitcoin_transaction_intents AS intent
                      JOIN public.chain_transactions AS spend
                        ON spend.id = withdrawal_transaction_id
                       AND spend.blockchain_id = NEW.blockchain_id
                     WHERE intent.withdrawal_id = NEW.withdrawal_id
                       AND intent.blockchain_id = NEW.blockchain_id
                       AND intent.txid = spend.tx_hash
                );
            ELSE
                sender_proved := signer_main_address IS NOT NULL AND
                    (CASE WHEN folds_case THEN lower(transaction_sender)
                          ELSE transaction_sender END)
                    IS NOT DISTINCT FROM
                    (CASE WHEN folds_case THEN lower(signer_main_address)
                          ELSE signer_main_address END);
            END IF;

            IF NOT sender_proved OR
               transaction_succeeded IS NULL OR
               NOT (
                   (withdrawal_status = 'confirmed' AND transaction_succeeded = TRUE) OR
                   (withdrawal_status = 'failed' AND transaction_succeeded = FALSE AND
                    withdrawal_failure_code = 'protocol_execution_failed')
               ) THEN
                RAISE EXCEPTION 'fee settlement requires a bound-signer confirmed or protocol-failed receipt'
                    USING ERRCODE = '23514';
            END IF;
            SELECT asset.decimals
              INTO native_decimals
              FROM chain_assets asset
             WHERE asset.id = NEW.chain_asset_id
               AND asset.blockchain_id = NEW.blockchain_id
               AND asset.standard = 'native'
               AND asset.amount_model = 'atomic_integer';
            IF NOT FOUND THEN
                RAISE EXCEPTION 'withdrawal network-fee settlement must use the network native asset'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_fee IS NULL OR transaction_fee <= 0 OR
               NEW.amount IS DISTINCT FROM transaction_fee THEN
                RAISE EXCEPTION 'withdrawal network-fee posting must equal the linked confirmed transaction fee'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_raw_fee IS NULL OR length(transaction_raw_fee) > 78 OR
               transaction_raw_fee !~ '^(0|[1-9][0-9]*)$' THEN
                RAISE EXCEPTION 'linked transaction fee raw/display values are inconsistent'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_raw_fee::numeric IS DISTINCT FROM
               transaction_fee * power(10::numeric, native_decimals) THEN
                RAISE EXCEPTION 'linked transaction fee raw/display values are inconsistent'
                    USING ERRCODE = '23514';
            END IF;
            IF fee_event_kind IS NOT NULL AND NOT EXISTS (
                SELECT 1
                  FROM chain_events event
                  JOIN chain_effects effect
                    ON effect.event_id = event.id
                   AND effect.blockchain_id = event.blockchain_id
                 WHERE event.chain_transaction_id = withdrawal_transaction_id
                   AND event.blockchain_id = NEW.blockchain_id
                   AND event.status = 'canonical'
                   AND event.finality IN ('confirmed', 'finalized')
                   AND event.event_kind = fee_event_kind
                   AND effect.chain_asset_id = NEW.chain_asset_id
                   AND effect.kind = 'fee'
                   AND (CASE WHEN folds_case THEN lower(effect.address) ELSE effect.address END)
                       = (CASE WHEN folds_case THEN lower(signer_main_address)
                               ELSE signer_main_address END)
                   AND effect.amount = -transaction_fee
                   AND effect.raw_amount = '-' || transaction_raw_fee
            ) THEN
                RAISE EXCEPTION 'fee settlement requires the exact canonical signer fee effect'
                    USING ERRCODE = '23514';
            END IF;
        ELSIF NEW.role = 'rent' THEN
            expected_purpose := 'account_rent';
            IF withdrawal_status <> 'confirmed' OR
               transaction_succeeded IS DISTINCT FROM TRUE THEN
                RAISE EXCEPTION 'rent settlement requires a confirmed successful withdrawal'
                    USING ERRCODE = '23514';
            END IF;
            SELECT asset.decimals
              INTO native_decimals
              FROM chain_assets asset
             WHERE asset.id = NEW.chain_asset_id
               AND asset.blockchain_id = NEW.blockchain_id
               AND asset.standard = 'native'
               AND asset.amount_model = 'atomic_integer';
            IF NOT FOUND THEN
                RAISE EXCEPTION 'withdrawal rent settlement must use the network native asset'
                    USING ERRCODE = '23514';
            END IF;
            -- Rent has no effect of its own to compare against: a payer's native
            -- debit is the fee plus the rent as one number. What can be compared
            -- is the immutable intent this system signed against the transaction
            -- that actually landed -- the same evidence Bitcoin's sender rests
            -- on above. An intent that funded nothing (rent_lamports = 0) proves
            -- no cost, so it can back no posting.
            IF NOT EXISTS (
                SELECT 1
                  FROM public.solana_transaction_intents AS funded
                  JOIN public.signed_transaction_intents AS signed_intent
                    ON signed_intent.id = funded.signed_transaction_intent_id
                  JOIN public.chain_transactions AS landed
                    ON landed.id = withdrawal_transaction_id
                   AND landed.blockchain_id = signed_intent.blockchain_id
                   AND landed.tx_hash = signed_intent.tx_hash
                 WHERE funded.withdrawal_id = NEW.withdrawal_id
                   AND funded.blockchain_id = NEW.blockchain_id
                   AND funded.rent_lamports > 0
                   AND funded.rent_lamports =
                       NEW.amount * power(10::numeric, native_decimals)
            ) THEN
                RAISE EXCEPTION 'rent settlement requires the landed intent that funded the account'
                    USING ERRCODE = '23514';
            END IF;
        ELSE
            RAISE EXCEPTION 'unsupported withdrawal settlement posting role %', NEW.role
                USING ERRCODE = '23514';
        END IF;

        IF NOT EXISTS (
            SELECT 1
              FROM withdrawal_reservations reservation
             WHERE reservation.settlement_posting_id = NEW.id
               AND reservation.status = 'consumed'
               AND reservation.withdrawal_id = NEW.withdrawal_id
               AND reservation.project_asset_account_id = NEW.project_asset_account_id
               AND reservation.project_id = NEW.project_id
               AND reservation.blockchain_id = NEW.blockchain_id
               AND reservation.chain_asset_id = NEW.chain_asset_id
               AND reservation.purpose = expected_purpose
               AND (
                   (expected_purpose = 'principal' AND reservation.amount = NEW.amount) OR
                   (expected_purpose = 'network_fee' AND reservation.amount >= NEW.amount) OR
                   -- Exactly, not at least. The fee is allowed to come in under
                   -- its hold because the chain reports what it actually cost;
                   -- rent is posted at the amount that was held, so a mismatch
                   -- means the two were computed from different things.
                   (expected_purpose = 'account_rent' AND reservation.amount = NEW.amount)
               )
        ) THEN
            RAISE EXCEPTION 'withdrawal settlement posting requires one matching consumed reservation'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'operator_adjustment' THEN
        SELECT audit.project_id
          INTO referenced_project
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND OR referenced_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'operator adjustment requires a project-scoped audit event'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'reversal' THEN
        SELECT original.amount,
               CASE WHEN original.direction = 'credit' THEN 'debit' ELSE 'credit' END
          INTO referenced_amount, referenced_direction
          FROM project_asset_postings original
         WHERE original.id = NEW.reverses_posting_id
           AND original.project_asset_account_id = NEW.project_asset_account_id;
        SELECT audit.project_id
          INTO referenced_project
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF referenced_amount IS NULL OR referenced_amount IS DISTINCT FROM NEW.amount OR
           referenced_direction IS DISTINCT FROM NEW.direction OR
           referenced_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'reversal must exactly invert one posting and have project-scoped audit provenance'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported project asset posting source %', NEW.source_type
            USING ERRCODE = '23514';
    END CASE;
    RETURN NEW;
END;
$_$;


ALTER FUNCTION public.validate_project_asset_posting_reference() OWNER TO fiatless_schema_owner;

--
-- Name: validate_signed_transaction_intent(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_signed_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    AS $_$
DECLARE
    current_status VARCHAR(16);
    current_fence BIGINT;
    current_owner VARCHAR(255);
    current_lease_expires_at TIMESTAMPTZ;
    nonce_status VARCHAR(32);
    nonce_withdrawal_fence BIGINT;
    nonce_owner VARCHAR(255);
    allocated_nonce NUMERIC;
    allocated_address TEXT;
BEGIN
    SELECT status, lease_fencing_token, lease_owner, lease_expires_at
      INTO current_status, current_fence, current_owner, current_lease_expires_at
      FROM withdrawals
     WHERE id = NEW.withdrawal_id
       AND project_id = NEW.project_id
       AND blockchain_id = NEW.blockchain_id
       AND chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR current_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_owner IS DISTINCT FROM NEW.signed_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'signed transaction intent was created by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;
    IF NEW.protocol = 'evm' THEN
        SELECT status, withdrawal_fencing_token, allocated_by, nonce, address
          INTO nonce_status, nonce_withdrawal_fence, nonce_owner, allocated_nonce, allocated_address
          FROM evm_nonce_allocations
         WHERE id = NEW.evm_nonce_allocation_id
           AND withdrawal_id = NEW.withdrawal_id
           AND blockchain_id = NEW.blockchain_id;
        IF NOT FOUND OR nonce_status NOT IN ('allocated', 'reconciliation_required') OR
           nonce_withdrawal_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
           nonce_owner IS DISTINCT FROM NEW.signed_by THEN
            RAISE EXCEPTION 'signed EVM transaction requires its live immutable nonce allocation'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.protocol_identity ->> 'nonce' IS DISTINCT FROM allocated_nonce::text OR
           NEW.protocol_identity ->> 'from_address' IS DISTINCT FROM allocated_address THEN
            RAISE EXCEPTION 'signed EVM protocol identity must match allocated nonce and source address'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.tx_hash !~ '^0x[0-9a-f]{64}$' THEN
            RAISE EXCEPTION 'signed EVM transaction hash must be canonical lowercase 32-byte hex'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$_$;


ALTER FUNCTION public.validate_signed_transaction_intent() OWNER TO fiatless_schema_owner;

--
-- Name: validate_withdrawal_asset_and_amount(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_withdrawal_asset_and_amount() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    configured_model VARCHAR(32);
    configured_decimals INTEGER;
    configured_revision BIGINT;
    configured_state VARCHAR(32);
    configured_withdraw BOOLEAN;
    integer_part TEXT;
    fraction_part TEXT;
    significant_digits TEXT;
    first_nonzero INTEGER;
    adjusted_exponent INTEGER;
BEGIN
    SELECT asset.amount_model,
           asset.decimals,
           state.allowlist_revision,
           state.state,
           state.withdraw_enabled
      INTO configured_model,
           configured_decimals,
           configured_revision,
           configured_state,
           configured_withdraw
      FROM chain_assets asset
      JOIN chain_asset_states state
        ON state.chain_asset_id = asset.id
       AND state.blockchain_id = asset.blockchain_id
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal asset does not belong to requested blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF configured_state <> 'active' OR NOT configured_withdraw THEN
        RAISE EXCEPTION 'withdrawal asset is not active for withdrawals'
            USING ERRCODE = '23514';
    END IF;
    IF configured_revision IS DISTINCT FROM NEW.allowlist_revision THEN
        RAISE EXCEPTION 'withdrawal allowlist revision is stale'
            USING ERRCODE = '23514';
    END IF;

    IF configured_model = 'atomic_integer' THEN
        IF trunc(NEW.amount * power(10::numeric, configured_decimals))
           IS DISTINCT FROM NEW.amount * power(10::numeric, configured_decimals) THEN
            RAISE EXCEPTION 'withdrawal amount exceeds asset decimal precision'
                USING ERRCODE = '23514';
        END IF;
    ELSIF configured_model = 'xrpl_decimal' THEN
        integer_part := split_part(NEW.raw_amount, '.', 1);
        fraction_part := CASE
            WHEN strpos(NEW.raw_amount, '.') > 0 THEN split_part(NEW.raw_amount, '.', 2)
            ELSE ''
        END;
        significant_digits := regexp_replace(
            rtrim(integer_part || fraction_part, '0'), '^0+', ''
        );
        IF length(significant_digits) = 0 OR length(significant_digits) > 16 THEN
            RAISE EXCEPTION 'XRPL issued amount exceeds canonical significant-digit range'
                USING ERRCODE = '23514';
        END IF;

        integer_part := ltrim(integer_part, '0');
        IF integer_part <> '' THEN
            adjusted_exponent := length(integer_part) - 1;
        ELSE
            first_nonzero := strpos(fraction_part, substr(significant_digits, 1, 1));
            adjusted_exponent := -first_nonzero;
        END IF;
        IF adjusted_exponent < -81 OR adjusted_exponent > 95 THEN
            RAISE EXCEPTION 'XRPL issued amount exceeds canonical exponent range'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported withdrawal amount model %', configured_model
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_withdrawal_asset_and_amount() OWNER TO fiatless_schema_owner;

--
-- Name: validate_withdrawal_confirmation_project_link(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_withdrawal_confirmation_project_link() RETURNS trigger
    LANGUAGE plpgsql
    AS $_$
DECLARE
    linked_hash TEXT;
    linked_state VARCHAR(16);
    linked_succeeded BOOLEAN;
    linked_chain_code TEXT;
BEGIN
    IF NEW.status NOT IN ('confirming', 'confirmed') THEN
        RETURN NEW;
    END IF;

    SELECT transaction.tx_hash, transaction.state, transaction.succeeded, chain.code
      INTO linked_hash, linked_state, linked_succeeded, linked_chain_code
      FROM chain_transactions transaction
      JOIN blockchains blockchain ON blockchain.id = transaction.blockchain_id
      JOIN chains chain ON chain.id = blockchain.chain_id
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND OR linked_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'withdrawal transaction hash differs from linked chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND linked_state <> 'confirmed' THEN
        RAISE EXCEPTION 'confirmed withdrawal requires a confirmed chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND
       (linked_chain_code IN ('ethereum', 'bsc') OR linked_chain_code ~ '^evm-[1-9][0-9]*$') AND
       linked_succeeded IS DISTINCT FROM TRUE THEN
        RAISE EXCEPTION 'confirmed EVM withdrawal requires a successful receipt outcome'
            USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM project_chain_transaction_roles visibility
         WHERE visibility.project_id = NEW.project_id
           AND visibility.chain_transaction_id = NEW.chain_transaction_id
           AND visibility.blockchain_id = NEW.blockchain_id
           AND visibility.role = 'withdrawal'
    ) THEN
        RAISE EXCEPTION 'withdrawal transaction is not visible to its project with withdrawal role'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$_$;


ALTER FUNCTION public.validate_withdrawal_confirmation_project_link() OWNER TO fiatless_schema_owner;

--
-- Name: validate_xrpl_issued_asset_issuer(); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.validate_xrpl_issued_asset_issuer() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    claimed_currency TEXT;
    claimed_issuer TEXT;
BEGIN
    IF NEW.standard <> 'xrpl_issued' THEN
        RETURN NEW;
    END IF;
    IF NEW.amount_model <> 'xrpl_decimal' OR NEW.decimals IS NOT NULL THEN
        -- An issued currency carried on a fixed scale would truncate every
        -- balance it holds to that scale. It has none: the value is a decimal
        -- with an exponent, and ck_chain_assets_amount_model already pairs the
        -- model with a NULL decimals. Saying it HERE names the asset standard
        -- that got it wrong instead of a constraint three layers down.
        RAISE EXCEPTION
            'XRPL issued asset % must use amount_model xrpl_decimal with no decimals', NEW.asset_key
            USING ERRCODE = '23514';
    END IF;

    claimed_currency := NEW.identity ->> 'currency';
    claimed_issuer := NEW.identity ->> 'issuer';
    IF claimed_currency IS NULL OR claimed_issuer IS NULL THEN
        RAISE EXCEPTION
            'XRPL issued asset % must name both a currency and an issuer', NEW.asset_key
            USING ERRCODE = '23514';
    END IF;
    -- The key IS the pair. Comparing them here is what stops an identity saying
    -- one issuer while the key -- which every runtime binding is derived from --
    -- says another.
    IF NEW.asset_key IS DISTINCT FROM 'xrpl:' || claimed_currency || ':' || claimed_issuer THEN
        RAISE EXCEPTION
            'XRPL issued asset key % does not spell its own (currency, issuer) identity', NEW.asset_key
            USING ERRCODE = '23514';
    END IF;

    IF NOT EXISTS (
        SELECT 1
          FROM public.xrpl_supported_issuers AS policy
         WHERE policy.blockchain_id = NEW.blockchain_id
           AND policy.issuer_address = claimed_issuer
    ) THEN
        RAISE EXCEPTION
            'XRPL issuer % is not approved on this network; approve it before admitting %',
            claimed_issuer, NEW.asset_key
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.validate_xrpl_issued_asset_issuer() OWNER TO fiatless_schema_owner;

--
-- Name: xrpl_account_can_fund_trust_line(uuid, text); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.xrpl_account_can_fund_trust_line(checked_blockchain_id uuid, checked_address text) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT COALESCE(
               (SELECT reserve.xrp_balance_drops >=
                       reserve.reserve_base_drops
                         + (reserve.owner_count + 1)::bigint * reserve.reserve_increment_drops
                  FROM public.xrpl_account_reserves AS reserve
                 WHERE reserve.blockchain_id = checked_blockchain_id
                   AND reserve.account_address = checked_address),
               false);
$$;


ALTER FUNCTION public.xrpl_account_can_fund_trust_line(checked_blockchain_id uuid, checked_address text) OWNER TO fiatless_schema_owner;

--
-- Name: xrpl_account_spendable_drops(uuid, text); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.xrpl_account_spendable_drops(checked_blockchain_id uuid, checked_address text) RETURNS bigint
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT GREATEST(
               0,
               reserve.xrp_balance_drops
                 - reserve.reserve_base_drops
                 - reserve.owner_count::bigint * reserve.reserve_increment_drops
           )
      FROM public.xrpl_account_reserves AS reserve
     WHERE reserve.blockchain_id = checked_blockchain_id
       AND reserve.account_address = checked_address;
$$;


ALTER FUNCTION public.xrpl_account_spendable_drops(checked_blockchain_id uuid, checked_address text) OWNER TO fiatless_schema_owner;

--
-- Name: xrpl_signed_send_is_provably_absent(uuid, uuid); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.xrpl_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.xrpl_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.xrpl_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND NOT EXISTS (
                          SELECT 1
                            FROM public.chain_sync_checkpoints AS checkpoint
                           WHERE checkpoint.blockchain_id = intent.blockchain_id
                             AND checkpoint.stream = 'live:xrpl:canonical:v1'
                             AND checkpoint.next_position > intent.last_ledger_sequence
                      )
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                 JOIN public.chain_transactions AS landed
                   ON landed.blockchain_id = signed.blockchain_id
                  AND landed.tx_hash = signed.tx_hash
                WHERE signed.withdrawal_id = checked_withdrawal_id
                  AND signed.blockchain_id = checked_blockchain_id
                  AND signed.protocol = 'xrpl'
           );
$$;


ALTER FUNCTION public.xrpl_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) OWNER TO fiatless_schema_owner;

--
-- Name: xrpl_trust_line_refusal(uuid, text, uuid, numeric, text); Type: FUNCTION; Schema: public; Owner: fiatless_schema_owner
--

CREATE FUNCTION public.xrpl_trust_line_refusal(checked_blockchain_id uuid, checked_address text, checked_chain_asset_id uuid, needed numeric, direction text) RETURNS text
    LANGUAGE plpgsql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    line public.xrpl_trust_lines%ROWTYPE;
    -- NOT named issuer_address. plpgsql resolves an unqualified name to the
    -- VARIABLE before the column, so `policy.issuer_address = issuer_address`
    -- with a variable of that name is ambiguous and the function raises 42702
    -- at runtime -- on every call, having compiled and installed cleanly.
    asset_issuer TEXT;
    issuer_requires_auth BOOLEAN;
BEGIN
    IF direction NOT IN ('send', 'receive') THEN
        RAISE EXCEPTION 'unknown XRPL trust line direction %', direction
            USING ERRCODE = '23514';
    END IF;
    IF needed IS NULL OR needed <= 0 THEN
        RAISE EXCEPTION 'an XRPL trust line check needs a positive amount'
            USING ERRCODE = '23514';
    END IF;

    SELECT asset.identity ->> 'issuer' INTO asset_issuer
      FROM public.chain_assets AS asset
     WHERE asset.id = checked_chain_asset_id
       AND asset.blockchain_id = checked_blockchain_id
       AND asset.standard = 'xrpl_issued';
    IF NOT FOUND THEN
        RETURN 'asset_is_not_an_xrpl_issued_currency';
    END IF;

    SELECT policy.requires_authorization INTO issuer_requires_auth
      FROM public.xrpl_supported_issuers AS policy
     WHERE policy.blockchain_id = checked_blockchain_id
       AND policy.issuer_address = asset_issuer;
    IF NOT FOUND THEN
        -- The approval was withdrawn, or this row predates the policy. Either
        -- way the operator has not said they will hold this issuer's paper.
        RETURN 'issuer_is_not_approved';
    END IF;

    -- The issuer itself never needs a trust line to its own currency: it has no
    -- balance in the line, it IS the obligation. A payment sourced from the
    -- issuer creates the currency.
    IF checked_address = asset_issuer THEN
        RETURN NULL;
    END IF;

    SELECT * INTO line
      FROM public.xrpl_trust_lines AS trust
     WHERE trust.blockchain_id = checked_blockchain_id
       AND trust.account_address = checked_address
       AND trust.chain_asset_id = checked_chain_asset_id;
    IF NOT FOUND THEN
        RETURN 'trust_line_is_not_provisioned';
    END IF;
    -- A zero limit with a zero balance is how an observer writes down "the node
    -- answered and there is no line here" -- rippled deletes a trust line the
    -- moment both reach zero, so this IS the closed state. It gets the same name
    -- as no row at all, because the operator's fix is the same one: create the
    -- line. Leaving it to fall through would instead report "the limit leaves no
    -- room", which sends them to raise a limit on an object that does not exist.
    IF line.trust_limit = 0 AND line.balance = 0 THEN
        RETURN 'trust_line_is_not_provisioned';
    END IF;
    IF line.peer_frozen THEN
        RETURN 'trust_line_is_frozen_by_the_issuer';
    END IF;
    IF line.frozen THEN
        RETURN 'trust_line_is_frozen_by_this_deployment';
    END IF;
    IF issuer_requires_auth AND NOT line.authorized THEN
        RETURN 'holder_is_not_authorized_by_the_issuer';
    END IF;

    IF direction = 'send' THEN
        IF line.balance < needed THEN
            RETURN 'trust_line_balance_is_insufficient';
        END IF;
    ELSE
        IF line.trust_limit - line.balance < needed THEN
            RETURN 'trust_line_limit_leaves_no_room';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;


ALTER FUNCTION public.xrpl_trust_line_refusal(checked_blockchain_id uuid, checked_address text, checked_chain_asset_id uuid, needed numeric, direction text) OWNER TO fiatless_schema_owner;

SET default_tablespace = '';

SET default_table_access_method = heap;

--
-- Name: TABLE chain_runtime_identities; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.chain_runtime_identities IS 'Immutable audited binding from an internal blockchain UUID to one CAIP-2 namespace/reference protocol identity.';

--
-- Name: COLUMN chain_runtime_identities.namespace; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.chain_runtime_identities.namespace IS 'CAIP-2 namespace, for example eip155. Protocol-specific loaders apply stricter reference rules.';

--
-- Name: COLUMN chain_runtime_identities.reference; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.chain_runtime_identities.reference IS 'CAIP-2 reference. EVM runtime composition requires a canonical positive int64 decimal eip155 reference.';

--
-- Name: TABLE chain_signer_bindings; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.chain_signer_bindings IS 'Immutable audited binding from a blockchain UUID to its custody derivation namespace and derived index-0 identity.';

--
-- Name: COLUMN evm_sweep_leg_executions.destination_address; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.evm_sweep_leg_executions.destination_address IS 'Logical beneficiary: the native recipient, the ERC-20 treasury, or — for a gas top-up — the source wallet being funded. The ERC-20 plan leg retains the transaction-envelope token contract.';

--
-- Name: COLUMN withdrawals.amount; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.withdrawals.amount IS 'Positive exact requested amount stored as unbounded PostgreSQL NUMERIC.';

--
-- Name: COLUMN withdrawals.raw_amount; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.withdrawals.raw_amount IS 'Canonical fixed-point string; API responses must serialize this value as JSON text.';

--
-- Name: COLUMN withdrawals.destination_type; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.withdrawals.destination_type IS 'The kind of OWNER address supplied: address for Bitcoin/EVM/Tron/XRPL and native SOL, wallet_owner for a Solana token withdrawal. Never a derived token account -- the outbound lane derives that itself from (owner, mint), so an already-derived account supplied here would seed a different one.';

--
-- Name: active_evm_address_lanes; Type: VIEW; Schema: public; Owner: fiatless_schema_owner
--

CREATE VIEW public.active_evm_address_lanes AS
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
          WHERE ((reservation.status)::text = 'active'::text)
        UNION ALL
         SELECT allocation.blockchain_id,
            allocation.address,
            'sweep'::text AS owner_kind,
            execution.evm_sweep_item_id AS owner_id
           FROM (public.evm_sweep_nonce_allocations allocation
             JOIN public.evm_sweep_leg_executions execution ON (((execution.id = allocation.evm_sweep_leg_execution_id) AND (execution.blockchain_id = allocation.blockchain_id))))
          WHERE ((allocation.status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text, ('operator_attention'::character varying)::text]))) lane;


ALTER VIEW public.active_evm_address_lanes OWNER TO fiatless_schema_owner;

--
-- Name: active_evm_nonce_lanes; Type: VIEW; Schema: public; Owner: fiatless_schema_owner
--

CREATE VIEW public.active_evm_nonce_lanes AS
 SELECT allocation.nonce_state_id,
    allocation.blockchain_id,
    allocation.address,
    'withdrawal'::text AS owner_kind,
    allocation.withdrawal_id AS owner_id
   FROM public.evm_nonce_allocations allocation
  WHERE ((allocation.status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text]))
UNION ALL
 SELECT allocation.nonce_state_id,
    allocation.blockchain_id,
    allocation.address,
    'sweep'::text AS owner_kind,
    allocation.evm_sweep_leg_execution_id AS owner_id
   FROM public.evm_sweep_nonce_allocations allocation
  WHERE ((allocation.status)::text = ANY (ARRAY[('allocated'::character varying)::text, ('signed'::character varying)::text, ('broadcast'::character varying)::text, ('reconciliation_required'::character varying)::text, ('operator_attention'::character varying)::text]));


ALTER VIEW public.active_evm_nonce_lanes OWNER TO fiatless_schema_owner;

--
-- Name: TABLE withdrawal_reservations; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.withdrawal_reservations IS 'Durable exact balance holds shared by every withdrawal/sweep-capable replica.';

--
-- Name: active_project_asset_holds; Type: VIEW; Schema: public; Owner: fiatless_schema_owner
--

CREATE VIEW public.active_project_asset_holds AS
 SELECT reservation.project_asset_account_id,
    reservation.project_id,
    reservation.blockchain_id,
    reservation.chain_asset_id,
    reservation.amount,
    reservation.raw_amount,
    'withdrawal'::text AS hold_kind,
    reservation.id AS hold_id,
    reservation.withdrawal_id AS owner_id,
    reservation.created_at
   FROM public.withdrawal_reservations reservation
  WHERE ((reservation.status)::text = 'active'::text)
UNION ALL
 SELECT reservation.project_asset_account_id,
    reservation.project_id,
    reservation.blockchain_id,
    reservation.native_chain_asset_id AS chain_asset_id,
    reservation.amount,
    reservation.raw_amount,
    'evm_sweep_fee'::text AS hold_kind,
    reservation.id AS hold_id,
    reservation.evm_sweep_item_id AS owner_id,
    reservation.created_at
   FROM public.evm_sweep_fee_reservations reservation
  WHERE ((reservation.status)::text = 'active'::text);


ALTER VIEW public.active_project_asset_holds OWNER TO fiatless_schema_owner;

--
-- Name: COLUMN admin_users.role; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.admin_users.role IS 'One of observer, operator, security_admin. operator and security_admin are incomparable by design; see admin-app/roles.ts.';

--
-- Name: COLUMN api_keys.key_hash; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.api_keys.key_hash IS 'One-way API-key digest or KDF result only. Plaintext credentials are forbidden.';

--
-- Name: COLUMN api_keys.rate_limit_per_minute; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.api_keys.rate_limit_per_minute IS 'Durable per-key inbound request ceiling. Changing it takes effect on the next request, without a restart.';

--
-- Name: TABLE api_rate_limit_counters; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.api_rate_limit_counters IS 'Fixed one-minute request counters shared by every replica. Derived state: safe to truncate.';

--
-- Name: TABLE bitcoin_sweep_broadcast_attempts; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.bitcoin_sweep_broadcast_attempts IS 'One fenced consolidation send per signed intent, opened before the bytes reach a node so a crash is recoverable by exact evidence.';

--
-- Name: COLUMN bitcoin_sweep_intents.signed_transaction_bytes; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.bitcoin_sweep_intents.signed_transaction_bytes IS 'Immutable signed consolidation wire bytes persisted before broadcast; never log or return this column.';

--
-- Name: COLUMN bitcoin_utxo_ingestion_cursors.replay_position; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.bitcoin_utxo_ingestion_cursors.replay_position IS 'Trailing cursor: positions in [replay_position, next_position) hold imported history whose outpoints are not materialised yet. Pulled back by the Bitcoin history page writer, walked ascending to next_position by the UTXO ingester before it advances the high-water mark.';

--
-- Name: COLUMN bitcoin_utxos.spent_by_reservation_id; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.bitcoin_utxos.spent_by_reservation_id IS 'The reservation this coin was spent under, carried over from reserved_by_reservation_id in the same statement that clears it; NULL for a coin spent outside any reservation.';

--
-- Name: COLUMN chain_effects.amount; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.chain_effects.amount IS 'Signed exact state delta stored as unbounded PostgreSQL NUMERIC (no typmod).';

--
-- Name: COLUMN chain_effects.raw_amount; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.chain_effects.raw_amount IS 'Canonical amount representation received from the node/indexer before normalization.';

--
-- Name: COLUMN chain_sync_checkpoints.next_position; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.chain_sync_checkpoints.next_position IS 'Next contiguous position. A wallet history boundary is frozen as next_position - 1 while this row is locked.';

--
-- Name: COLUMN chain_sync_checkpoints.scanner_stale; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.chain_sync_checkpoints.scanner_stale IS 'True until a scanner has persisted a recent, continuously verified canonical head.';

--
-- Name: COLUMN chain_transactions.scanner_stale; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.chain_transactions.scanner_stale IS 'True when confirmation progress was calculated from an out-of-date scanner checkpoint.';

--
-- Name: COLUMN chain_transactions.fee; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.chain_transactions.fee IS 'Exact transaction fee stored as unbounded PostgreSQL NUMERIC (no typmod).';

--
-- Name: COLUMN chain_transactions.raw_fee; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.chain_transactions.raw_fee IS 'Canonical fee representation received from the chain before normalization.';

--
-- Name: COLUMN chain_transactions.succeeded; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.chain_transactions.succeeded IS 'Nullable receipt-proven protocol execution outcome; a known value is immutable.';

--
-- Name: COLUMN chain_transactions.canonicality_generation; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.chain_transactions.canonicality_generation IS 'Database-owned count of transitions into confirmed or reverted; used for transaction-global exactly-once canonicality events even when block hashes repeat.';

--
-- Name: COLUMN deposit_wallets.history_enrollment_attempts; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.deposit_wallets.history_enrollment_attempts IS 'Consecutive failed pre-cutover history enrollment attempts. Leading sort key of the enrollment scan; reset by the failed transition and by a successful enrollment.';

--
-- Name: COLUMN deposit_wallets.history_enrollment_error; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.deposit_wallets.history_enrollment_error IS 'Operator-facing reason the last enrollment attempt failed. Never returned by the external API.';

--
-- Name: TABLE evm_sweep_canonical_reorg_account_fences; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.evm_sweep_canonical_reorg_account_fences IS 'Append-only ownership of frozen project asset accounts by unresolved EVM sweep reorg cases.';

--
-- Name: TABLE evm_sweep_canonical_reorg_cases; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.evm_sweep_canonical_reorg_cases IS 'Durable fail-closed overlay for a settled EVM sweep leg orphaned by a canonical reorg.';

--
-- Name: TABLE evm_sweep_signed_transaction_intents; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.evm_sweep_signed_transaction_intents IS 'Immutable EVM sweep bytes. Network hash and byte-digest uniqueness is enforced within the sweep family; cross-family withdrawal/sweep collision arbitration remains an explicit pre-mainnet ADR and migration gate.';

--
-- Name: COLUMN history_backfill_jobs.frozen_upper_boundary; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.history_backfill_jobs.frozen_upper_boundary IS 'Chain-adapter boundary captured once and never advanced by historical paging.';

--
-- Name: COLUMN history_backfill_jobs.opaque_cursor; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.history_backfill_jobs.opaque_cursor IS 'Provider-owned JSONB resume state; shared job infrastructure must round-trip it unchanged.';

--
-- Name: COLUMN history_backfill_jobs.attempt_count; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.history_backfill_jobs.attempt_count IS 'Consecutive failed deliveries. A successful page resets this value to zero.';

--
-- Name: COLUMN history_backfill_jobs.delivery_count; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.history_backfill_jobs.delivery_count IS 'Total claimed page deliveries; unlike attempt_count this value is never an exhaustion budget.';

--
-- Name: COLUMN outbound_broadcast_attempts.reconciliation_case_id; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.outbound_broadcast_attempts.reconciliation_case_id IS 'When non-NULL, this exact-byte attempt is owned by a matching RUNNING fenced reconciliation case.';

--
-- Name: TABLE outbound_canonical_reorg_account_fences; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.outbound_canonical_reorg_account_fences IS 'Append-only ownership of frozen project asset accounts by unresolved canonical reorg cases, for the holds of the case''s own signing generation.';

--
-- Name: TABLE outbound_canonical_reorg_cases; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.outbound_canonical_reorg_cases IS 'Durable fail-closed overlay for an exact signed EVM withdrawal orphaned by a canonical reorg.';

--
-- Name: TABLE outbound_canonical_reorg_posting_links; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.outbound_canonical_reorg_posting_links IS 'Append-only semantic links for settlement reversal and reversal-of-reversal re-debit chains.';

--
-- Name: TABLE outbound_reconciliation_cases; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.outbound_reconciliation_cases IS 'Durable crash/ambiguous-broadcast reconciliation with explicit operator-attention lifecycle.';

--
-- Name: COLUMN outbox_events.deduplication_key; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.outbox_events.deduplication_key IS 'Stable domain event identity used to make transactional emission idempotent.';

--
-- Name: COLUMN project_asset_postings.amount; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.project_asset_postings.amount IS 'Positive exact posting magnitude stored as unbounded PostgreSQL NUMERIC; direction carries the sign.';

--
-- Name: TABLE project_chain_transaction_roles; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.project_chain_transaction_roles IS 'Append-only multi-role project visibility; compatibility project_chain_transactions rows remain.';

--
-- Name: TABLE project_chain_transactions; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.project_chain_transactions IS 'Project-scoped visibility projection for global protocol transactions.';

--
-- Name: COLUMN projects.rate_limit_per_minute; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.projects.rate_limit_per_minute IS 'Durable per-project inbound request ceiling, shared by every key the project owns.';

--
-- Name: COLUMN signed_transaction_intents.signed_transaction_bytes; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.signed_transaction_intents.signed_transaction_bytes IS 'Immutable signed wire bytes persisted before broadcast; never log or return this column.';

--
-- Name: TABLE task_health; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.task_health IS 'Last start/success/failure and stuck-run evidence per RECURRING task name, shared by every replica; read by /readyz and the scrape. One-shot per-wallet jobs are tracked in history_backfill_jobs instead.';

--
-- Name: COLUMN task_health.runner_id; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.task_health.runner_id IS 'Identity of the process that wrote this row last. Attribution only; the key is the task name.';

--
-- Name: COLUMN task_health.consecutive_failures; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.task_health.consecutive_failures IS 'Reset to zero by a success. A lane failing repeatedly is a provider or node problem, not a backlog.';

--
-- Name: TABLE tron_transaction_intents; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.tron_transaction_intents IS 'Immutable signed parameters of one Tron outbound transaction. The expiration is the durable proof that a transaction can no longer be included, which is what replaces the EVM nonce for resolving an ambiguous send.';

--
-- Name: COLUMN webhook_deliveries.replay_generation; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.webhook_deliveries.replay_generation IS 'Zero for the fan-out delivery; N for the Nth manual replay of the same event to the same endpoint.';

--
-- Name: COLUMN webhook_deliveries.replayed_from_delivery_id; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.webhook_deliveries.replayed_from_delivery_id IS 'The delivery this replay was requested from. Its own row is never modified.';

--
-- Name: TABLE xrpl_account_reserves; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.xrpl_account_reserves IS 'Last observed XRP balance, owner count and network reserve parameters per XRPL account.';

--
-- Name: TABLE xrpl_supported_issuers; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.xrpl_supported_issuers IS 'Operator policy: the exact XRPL accounts whose issued currencies this deployment will hold.';

--
-- Name: TABLE xrpl_sweep_account_reserves; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.xrpl_sweep_account_reserves IS 'Immutable XRP reserve evidence for one sweep balance observation: what the account held, how many objects it owned, and the network parameters, all read together.';

--
-- Name: COLUMN xrpl_transaction_intents.issued_value; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON COLUMN public.xrpl_transaction_intents.issued_value IS 'The exact decimal value signed into the Payment Amount object. NUMERIC without a typmod: an issued amount has no fixed scale.';

--
-- Name: TABLE xrpl_trust_lines; Type: COMMENT; Schema: public; Owner: fiatless_schema_owner
--

COMMENT ON TABLE public.xrpl_trust_lines IS 'Last observed XRPL trust line per (holder account, issued asset). A missing row means not provisioned, never "unknown, assume fine".';

--
-- Name: admin_users admin_users_email_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.admin_users
    ADD CONSTRAINT admin_users_email_key UNIQUE (email);

--
-- Name: admin_users admin_users_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.admin_users
    ADD CONSTRAINT admin_users_pkey PRIMARY KEY (id);

--
-- Name: api_keys api_keys_key_prefix_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.api_keys
    ADD CONSTRAINT api_keys_key_prefix_key UNIQUE (key_prefix);

--
-- Name: api_keys api_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.api_keys
    ADD CONSTRAINT api_keys_pkey PRIMARY KEY (id);

--
-- Name: api_rate_limit_counters api_rate_limit_counters_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.api_rate_limit_counters
    ADD CONSTRAINT api_rate_limit_counters_pkey PRIMARY KEY (subject_type, subject_id);

--
-- Name: asset_allowlist_revisions asset_allowlist_revisions_blockchain_id_content_hash_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.asset_allowlist_revisions
    ADD CONSTRAINT asset_allowlist_revisions_blockchain_id_content_hash_key UNIQUE (blockchain_id, content_hash);

--
-- Name: asset_allowlist_revisions asset_allowlist_revisions_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.asset_allowlist_revisions
    ADD CONSTRAINT asset_allowlist_revisions_pkey PRIMARY KEY (blockchain_id, revision);

--
-- Name: audit_events audit_events_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.audit_events
    ADD CONSTRAINT audit_events_pkey PRIMARY KEY (id);

--
-- Name: bitcoin_sweep_broadcast_attempts bitcoin_sweep_broadcast_attempts_attempt_token_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_broadcast_attempts
    ADD CONSTRAINT bitcoin_sweep_broadcast_attempts_attempt_token_key UNIQUE (attempt_token);

--
-- Name: bitcoin_sweep_broadcast_attempts bitcoin_sweep_broadcast_attempts_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_broadcast_attempts
    ADD CONSTRAINT bitcoin_sweep_broadcast_attempts_pkey PRIMARY KEY (id);

--
-- Name: bitcoin_sweep_intents bitcoin_sweep_intents_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_intents
    ADD CONSTRAINT bitcoin_sweep_intents_pkey PRIMARY KEY (id);

--
-- Name: bitcoin_sweep_runs bitcoin_sweep_runs_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_runs
    ADD CONSTRAINT bitcoin_sweep_runs_pkey PRIMARY KEY (id);

--
-- Name: bitcoin_sweep_transaction_links bitcoin_sweep_transaction_links_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_transaction_links
    ADD CONSTRAINT bitcoin_sweep_transaction_links_pkey PRIMARY KEY (id);

--
-- Name: bitcoin_transaction_intents bitcoin_transaction_intents_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_transaction_intents
    ADD CONSTRAINT bitcoin_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);

--
-- Name: bitcoin_utxo_ingestion_cursors bitcoin_utxo_ingestion_cursors_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_utxo_ingestion_cursors
    ADD CONSTRAINT bitcoin_utxo_ingestion_cursors_pkey PRIMARY KEY (blockchain_id);

--
-- Name: bitcoin_utxo_reservations bitcoin_utxo_reservations_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_utxo_reservations
    ADD CONSTRAINT bitcoin_utxo_reservations_pkey PRIMARY KEY (id);

--
-- Name: bitcoin_utxos bitcoin_utxos_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_utxos
    ADD CONSTRAINT bitcoin_utxos_pkey PRIMARY KEY (id);

--
-- Name: blockchain_parses blockchain_parses_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.blockchain_parses
    ADD CONSTRAINT blockchain_parses_pkey PRIMARY KEY (blockchain_id);

--
-- Name: blockchains blockchains_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.blockchains
    ADD CONSTRAINT blockchains_pkey PRIMARY KEY (id);

--
-- Name: chain_asset_states chain_asset_states_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_asset_states
    ADD CONSTRAINT chain_asset_states_pkey PRIMARY KEY (chain_asset_id);

--
-- Name: chain_assets chain_assets_legacy_token_id_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_assets
    ADD CONSTRAINT chain_assets_legacy_token_id_key UNIQUE (legacy_token_id);

--
-- Name: chain_assets chain_assets_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_assets
    ADD CONSTRAINT chain_assets_pkey PRIMARY KEY (id);

--
-- Name: chain_blocks chain_blocks_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_blocks
    ADD CONSTRAINT chain_blocks_pkey PRIMARY KEY (id);

--
-- Name: chain_effects chain_effects_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_effects
    ADD CONSTRAINT chain_effects_pkey PRIMARY KEY (id);

--
-- Name: chain_event_observations chain_event_observations_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_event_observations
    ADD CONSTRAINT chain_event_observations_pkey PRIMARY KEY (id);

--
-- Name: chain_events chain_events_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_events
    ADD CONSTRAINT chain_events_pkey PRIMARY KEY (id);

--
-- Name: chain_ingest_conflicts chain_ingest_conflicts_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_ingest_conflicts
    ADD CONSTRAINT chain_ingest_conflicts_pkey PRIMARY KEY (id);

--
-- Name: chain_runtime_identities chain_runtime_identities_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_runtime_identities
    ADD CONSTRAINT chain_runtime_identities_pkey PRIMARY KEY (blockchain_id);

--
-- Name: chain_signer_bindings chain_signer_bindings_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_signer_bindings
    ADD CONSTRAINT chain_signer_bindings_pkey PRIMARY KEY (blockchain_id);

--
-- Name: chain_sync_checkpoints chain_sync_checkpoints_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_sync_checkpoints
    ADD CONSTRAINT chain_sync_checkpoints_pkey PRIMARY KEY (id);

--
-- Name: chain_transactions chain_transactions_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_transactions
    ADD CONSTRAINT chain_transactions_pkey PRIMARY KEY (id);

--
-- Name: chains chains_code_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chains
    ADD CONSTRAINT chains_code_key UNIQUE (code);

--
-- Name: chains chains_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chains
    ADD CONSTRAINT chains_pkey PRIMARY KEY (id);

--
-- Name: bitcoin_sweep_intents ck_bitcoin_sweep_intents_exact_bytes; Type: CHECK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE public.bitcoin_sweep_intents
    ADD CONSTRAINT ck_bitcoin_sweep_intents_exact_bytes CHECK (((signed_transaction_bytes IS NOT NULL) AND ((octet_length(signed_transaction_bytes) >= 1) AND (octet_length(signed_transaction_bytes) <= 1048576)) AND (signed_transaction_sha256 IS NOT NULL) AND (octet_length(signed_transaction_sha256) = 32) AND (signed_transaction_sha256 = sha256(signed_transaction_bytes)))) NOT VALID;

--
-- Name: coins coins_code_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.coins
    ADD CONSTRAINT coins_code_key UNIQUE (code);

--
-- Name: coins coins_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.coins
    ADD CONSTRAINT coins_pkey PRIMARY KEY (id);

--
-- Name: confirmation_policies confirmation_policies_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.confirmation_policies
    ADD CONSTRAINT confirmation_policies_pkey PRIMARY KEY (id, version);

--
-- Name: confirmation_policy_heads confirmation_policy_heads_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.confirmation_policy_heads
    ADD CONSTRAINT confirmation_policy_heads_pkey PRIMARY KEY (blockchain_id);

--
-- Name: deposit_wallet_requested_assets deposit_wallet_requested_assets_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallet_requested_assets
    ADD CONSTRAINT deposit_wallet_requested_assets_pkey PRIMARY KEY (deposit_wallet_id, chain_asset_id);

--
-- Name: deposit_wallets deposit_wallets_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallets
    ADD CONSTRAINT deposit_wallets_pkey PRIMARY KEY (id);

--
-- Name: deposit_wallets deposit_wallets_wallet_id_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallets
    ADD CONSTRAINT deposit_wallets_wallet_id_key UNIQUE (wallet_id);

--
-- Name: evm_account_nonce_states evm_account_nonce_states_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_account_nonce_states
    ADD CONSTRAINT evm_account_nonce_states_pkey PRIMARY KEY (id);

--
-- Name: evm_nonce_allocations evm_nonce_allocations_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_nonce_allocations
    ADD CONSTRAINT evm_nonce_allocations_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_balance_observations evm_sweep_balance_observations_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT evm_sweep_balance_observations_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_broadcast_attempts evm_sweep_broadcast_attempts_attempt_token_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT evm_sweep_broadcast_attempts_attempt_token_key UNIQUE (attempt_token);

--
-- Name: evm_sweep_broadcast_attempts evm_sweep_broadcast_attempts_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT evm_sweep_broadcast_attempts_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_canonical_reorg_account_fences evm_sweep_canonical_reorg_account_fences_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_account_fences
    ADD CONSTRAINT evm_sweep_canonical_reorg_account_fences_pkey PRIMARY KEY (case_id, project_asset_account_id, purpose);

--
-- Name: evm_sweep_canonical_reorg_cases evm_sweep_canonical_reorg_cases_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_erc20_balance_observations evm_sweep_erc20_balance_observations_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT evm_sweep_erc20_balance_observations_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_erc20_plan_legs evm_sweep_erc20_plan_legs_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT evm_sweep_erc20_plan_legs_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_erc20_plans evm_sweep_erc20_plans_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT evm_sweep_erc20_plans_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_fee_reservations evm_sweep_fee_reservations_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT evm_sweep_fee_reservations_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_fee_reservations evm_sweep_fee_reservations_reservation_token_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT evm_sweep_fee_reservations_reservation_token_key UNIQUE (reservation_token);

--
-- Name: evm_sweep_fee_settlements evm_sweep_fee_settlements_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_settlements
    ADD CONSTRAINT evm_sweep_fee_settlements_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_items evm_sweep_items_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT evm_sweep_items_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_leg_executions evm_sweep_leg_executions_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT evm_sweep_leg_executions_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_native_plans evm_sweep_native_plans_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_native_plans
    ADD CONSTRAINT evm_sweep_native_plans_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_nonce_allocations evm_sweep_nonce_allocations_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT evm_sweep_nonce_allocations_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_reconciliation_cases evm_sweep_reconciliation_cases_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT evm_sweep_reconciliation_cases_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_sessions evm_sweep_sessions_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_sessions
    ADD CONSTRAINT evm_sweep_sessions_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_signed_transaction_intents evm_sweep_signed_transaction_intents_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT evm_sweep_signed_transaction_intents_pkey PRIMARY KEY (id);

--
-- Name: evm_sweep_transaction_links evm_sweep_transaction_links_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT evm_sweep_transaction_links_pkey PRIMARY KEY (id);

--
-- Name: history_backfill_job_assets history_backfill_job_assets_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.history_backfill_job_assets
    ADD CONSTRAINT history_backfill_job_assets_pkey PRIMARY KEY (history_backfill_job_id, chain_asset_id);

--
-- Name: history_backfill_jobs history_backfill_jobs_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.history_backfill_jobs
    ADD CONSTRAINT history_backfill_jobs_pkey PRIMARY KEY (id);

--
-- Name: idempotency_keys idempotency_keys_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.idempotency_keys
    ADD CONSTRAINT idempotency_keys_pkey PRIMARY KEY (id);

--
-- Name: outbound_broadcast_attempts outbound_broadcast_attempts_attempt_token_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_broadcast_attempts
    ADD CONSTRAINT outbound_broadcast_attempts_attempt_token_key UNIQUE (attempt_token);

--
-- Name: outbound_broadcast_attempts outbound_broadcast_attempts_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_broadcast_attempts
    ADD CONSTRAINT outbound_broadcast_attempts_pkey PRIMARY KEY (id);

--
-- Name: outbound_canonical_reorg_account_fences outbound_canonical_reorg_account_fences_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_account_fences
    ADD CONSTRAINT outbound_canonical_reorg_account_fences_pkey PRIMARY KEY (case_id, project_asset_account_id, purpose);

--
-- Name: outbound_canonical_reorg_cases outbound_canonical_reorg_cases_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT outbound_canonical_reorg_cases_pkey PRIMARY KEY (id);

--
-- Name: outbound_canonical_reorg_posting_links outbound_canonical_reorg_posting_links_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_posting_links
    ADD CONSTRAINT outbound_canonical_reorg_posting_links_pkey PRIMARY KEY (case_id, posting_id, role);

--
-- Name: outbound_reconciliation_cases outbound_reconciliation_cases_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_reconciliation_cases
    ADD CONSTRAINT outbound_reconciliation_cases_pkey PRIMARY KEY (id);

--
-- Name: outbox_events outbox_events_deduplication_key_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbox_events
    ADD CONSTRAINT outbox_events_deduplication_key_key UNIQUE (deduplication_key);

--
-- Name: outbox_events outbox_events_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbox_events
    ADD CONSTRAINT outbox_events_pkey PRIMARY KEY (id);

--
-- Name: xrpl_account_reserves pk_xrpl_account_reserves; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_account_reserves
    ADD CONSTRAINT pk_xrpl_account_reserves PRIMARY KEY (blockchain_id, account_address);

--
-- Name: xrpl_supported_issuers pk_xrpl_supported_issuers; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_supported_issuers
    ADD CONSTRAINT pk_xrpl_supported_issuers PRIMARY KEY (blockchain_id, issuer_address);

--
-- Name: xrpl_trust_lines pk_xrpl_trust_lines; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_trust_lines
    ADD CONSTRAINT pk_xrpl_trust_lines PRIMARY KEY (blockchain_id, account_address, chain_asset_id);

--
-- Name: project_asset_accounts project_asset_accounts_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_accounts
    ADD CONSTRAINT project_asset_accounts_pkey PRIMARY KEY (id);

--
-- Name: project_asset_postings project_asset_postings_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_postings
    ADD CONSTRAINT project_asset_postings_pkey PRIMARY KEY (id);

--
-- Name: project_chain_transaction_roles project_chain_transaction_roles_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_chain_transaction_roles
    ADD CONSTRAINT project_chain_transaction_roles_pkey PRIMARY KEY (project_id, chain_transaction_id, role);

--
-- Name: project_chain_transactions project_chain_transactions_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_chain_transactions
    ADD CONSTRAINT project_chain_transactions_pkey PRIMARY KEY (project_id, chain_transaction_id);

--
-- Name: projects projects_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.projects
    ADD CONSTRAINT projects_pkey PRIMARY KEY (id);

--
-- Name: projects projects_slug_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.projects
    ADD CONSTRAINT projects_slug_key UNIQUE (slug);

--
-- Name: signed_transaction_intents signed_transaction_intents_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.signed_transaction_intents
    ADD CONSTRAINT signed_transaction_intents_pkey PRIMARY KEY (id);

--
-- Name: solana_sweep_transaction_intents solana_sweep_transaction_intents_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.solana_sweep_transaction_intents
    ADD CONSTRAINT solana_sweep_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);

--
-- Name: solana_transaction_intents solana_transaction_intents_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.solana_transaction_intents
    ADD CONSTRAINT solana_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);

--
-- Name: sweeping_sessions sweeping_sessions_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.sweeping_sessions
    ADD CONSTRAINT sweeping_sessions_pkey PRIMARY KEY (id);

--
-- Name: sweeps sweeps_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.sweeps
    ADD CONSTRAINT sweeps_pkey PRIMARY KEY (transaction_id);

--
-- Name: task_health task_health_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.task_health
    ADD CONSTRAINT task_health_pkey PRIMARY KEY (task_name);

--
-- Name: tokens tokens_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.tokens
    ADD CONSTRAINT tokens_pkey PRIMARY KEY (id);

--
-- Name: transactions transactions_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.transactions
    ADD CONSTRAINT transactions_pkey PRIMARY KEY (id);

--
-- Name: tron_sweep_transaction_intents tron_sweep_transaction_intents_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.tron_sweep_transaction_intents
    ADD CONSTRAINT tron_sweep_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);

--
-- Name: tron_transaction_intents tron_transaction_intents_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.tron_transaction_intents
    ADD CONSTRAINT tron_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);

--
-- Name: api_keys uq_api_keys_id_project; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.api_keys
    ADD CONSTRAINT uq_api_keys_id_project UNIQUE (id, project_id);

--
-- Name: api_keys uq_api_keys_project_name; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.api_keys
    ADD CONSTRAINT uq_api_keys_project_name UNIQUE (project_id, name);

--
-- Name: bitcoin_sweep_broadcast_attempts uq_bitcoin_sweep_broadcast_attempts_intent; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_broadcast_attempts
    ADD CONSTRAINT uq_bitcoin_sweep_broadcast_attempts_intent UNIQUE (sweep_intent_id);

--
-- Name: bitcoin_sweep_intents uq_bitcoin_sweep_intents_run_txid; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_intents
    ADD CONSTRAINT uq_bitcoin_sweep_intents_run_txid UNIQUE (run_id, txid);

--
-- Name: bitcoin_sweep_transaction_links uq_bitcoin_sweep_transaction_links_address; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_transaction_links
    ADD CONSTRAINT uq_bitcoin_sweep_transaction_links_address UNIQUE (chain_transaction_id, blockchain_id, address);

--
-- Name: bitcoin_transaction_intents uq_bitcoin_transaction_intents_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_transaction_intents
    ADD CONSTRAINT uq_bitcoin_transaction_intents_identity UNIQUE (signed_transaction_intent_id, withdrawal_id, blockchain_id);

--
-- Name: chain_asset_states uq_chain_asset_states_asset_blockchain; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_asset_states
    ADD CONSTRAINT uq_chain_asset_states_asset_blockchain UNIQUE (chain_asset_id, blockchain_id);

--
-- Name: chain_assets uq_chain_assets_blockchain_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_assets
    ADD CONSTRAINT uq_chain_assets_blockchain_key UNIQUE (blockchain_id, asset_key);

--
-- Name: chain_assets uq_chain_assets_id_blockchain; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_assets
    ADD CONSTRAINT uq_chain_assets_id_blockchain UNIQUE (id, blockchain_id);

--
-- Name: chain_blocks uq_chain_blocks_id_blockchain; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_blocks
    ADD CONSTRAINT uq_chain_blocks_id_blockchain UNIQUE (id, blockchain_id);

--
-- Name: chain_effects uq_chain_effects_event_index; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_effects
    ADD CONSTRAINT uq_chain_effects_event_index UNIQUE (event_id, effect_index);

--
-- Name: chain_effects uq_chain_effects_event_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_effects
    ADD CONSTRAINT uq_chain_effects_event_key UNIQUE (event_id, effect_key);

--
-- Name: chain_event_observations uq_chain_event_observations_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_event_observations
    ADD CONSTRAINT uq_chain_event_observations_identity UNIQUE (blockchain_id, chain_event_id, source, provider, observation_key);

--
-- Name: chain_events uq_chain_events_blockchain_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_events
    ADD CONSTRAINT uq_chain_events_blockchain_key UNIQUE (blockchain_id, event_key);

--
-- Name: chain_events uq_chain_events_id_blockchain; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_events
    ADD CONSTRAINT uq_chain_events_id_blockchain UNIQUE (id, blockchain_id);

--
-- Name: chain_runtime_identities uq_chain_runtime_identities_protocol; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_runtime_identities
    ADD CONSTRAINT uq_chain_runtime_identities_protocol UNIQUE (namespace, reference);

--
-- Name: chain_sync_checkpoints uq_chain_sync_checkpoints_stream; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_sync_checkpoints
    ADD CONSTRAINT uq_chain_sync_checkpoints_stream UNIQUE (blockchain_id, stream);

--
-- Name: chain_transactions uq_chain_transactions_chain_hash; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_transactions
    ADD CONSTRAINT uq_chain_transactions_chain_hash UNIQUE (blockchain_id, tx_hash);

--
-- Name: chain_transactions uq_chain_transactions_id_blockchain; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_transactions
    ADD CONSTRAINT uq_chain_transactions_id_blockchain UNIQUE (id, blockchain_id);

--
-- Name: confirmation_policies uq_confirmation_policies_chain_version; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.confirmation_policies
    ADD CONSTRAINT uq_confirmation_policies_chain_version UNIQUE (id, version, blockchain_id);

--
-- Name: deposit_wallet_requested_assets uq_deposit_requested_assets_snapshot; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallet_requested_assets
    ADD CONSTRAINT uq_deposit_requested_assets_snapshot UNIQUE (deposit_wallet_id, chain_asset_id, blockchain_id, allowlist_revision);

--
-- Name: deposit_wallets uq_deposit_wallets_id_blockchain; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallets
    ADD CONSTRAINT uq_deposit_wallets_id_blockchain UNIQUE (id, blockchain_id);

--
-- Name: deposit_wallets uq_deposit_wallets_id_project_blockchain; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallets
    ADD CONSTRAINT uq_deposit_wallets_id_project_blockchain UNIQUE (id, project_id, blockchain_id);

--
-- Name: deposit_wallets uq_deposit_wallets_project_network_external; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallets
    ADD CONSTRAINT uq_deposit_wallets_project_network_external UNIQUE (project_id, blockchain_id, external_id);

--
-- Name: evm_account_nonce_states uq_evm_account_nonce_states_account; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_account_nonce_states
    ADD CONSTRAINT uq_evm_account_nonce_states_account UNIQUE (blockchain_id, address);

--
-- Name: evm_account_nonce_states uq_evm_account_nonce_states_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_account_nonce_states
    ADD CONSTRAINT uq_evm_account_nonce_states_identity UNIQUE (id, blockchain_id, address);

--
-- Name: evm_nonce_allocations uq_evm_nonce_allocations_fence; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_nonce_allocations
    ADD CONSTRAINT uq_evm_nonce_allocations_fence UNIQUE (nonce_state_id, allocation_fencing_token);

--
-- Name: evm_nonce_allocations uq_evm_nonce_allocations_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_nonce_allocations
    ADD CONSTRAINT uq_evm_nonce_allocations_identity UNIQUE (id, withdrawal_id, blockchain_id);

--
-- Name: evm_nonce_allocations uq_evm_nonce_allocations_nonce; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_nonce_allocations
    ADD CONSTRAINT uq_evm_nonce_allocations_nonce UNIQUE (nonce_state_id, nonce);

--
-- Name: evm_nonce_allocations uq_evm_nonce_allocations_withdrawal_generation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_nonce_allocations
    ADD CONSTRAINT uq_evm_nonce_allocations_withdrawal_generation UNIQUE (withdrawal_id, generation);

--
-- Name: evm_sweep_balance_observations uq_evm_sweep_balance_observations_evidence; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT uq_evm_sweep_balance_observations_evidence UNIQUE (evm_sweep_item_id, block_id, confirmation_policy_id, confirmation_policy_version);

--
-- Name: evm_sweep_balance_observations uq_evm_sweep_balance_observations_id_item_network; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT uq_evm_sweep_balance_observations_id_item_network UNIQUE (id, evm_sweep_item_id, blockchain_id);

--
-- Name: evm_sweep_broadcast_attempts uq_evm_sweep_broadcast_attempt_number; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT uq_evm_sweep_broadcast_attempt_number UNIQUE (signed_transaction_intent_id, attempt_number);

--
-- Name: evm_sweep_broadcast_attempts uq_evm_sweep_broadcast_attempts_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT uq_evm_sweep_broadcast_attempts_identity UNIQUE (id, signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id);

--
-- Name: evm_sweep_canonical_reorg_account_fences uq_evm_sweep_canonical_reorg_account_fence_purpose; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_account_fences
    ADD CONSTRAINT uq_evm_sweep_canonical_reorg_account_fence_purpose UNIQUE (case_id, purpose);

--
-- Name: evm_sweep_canonical_reorg_cases uq_evm_sweep_canonical_reorg_case_generation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT uq_evm_sweep_canonical_reorg_case_generation UNIQUE (evm_sweep_leg_execution_id, generation);

--
-- Name: evm_sweep_canonical_reorg_cases uq_evm_sweep_canonical_reorg_case_scope; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT uq_evm_sweep_canonical_reorg_case_scope UNIQUE (id, project_id, blockchain_id);

--
-- Name: evm_sweep_erc20_plan_legs uq_evm_sweep_erc20_execution_leg; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT uq_evm_sweep_erc20_execution_leg UNIQUE (id, erc20_plan_id, blockchain_id, ordinal, kind, from_address);

--
-- Name: evm_sweep_erc20_plans uq_evm_sweep_erc20_execution_plan; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT uq_evm_sweep_erc20_execution_plan UNIQUE (id, evm_sweep_item_id, blockchain_id, token_chain_asset_id, plan_generation, source_address, treasury_address);

--
-- Name: evm_sweep_erc20_balance_observations uq_evm_sweep_erc20_observations_evidence; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT uq_evm_sweep_erc20_observations_evidence UNIQUE (evm_sweep_item_id, block_id, confirmation_policy_id, confirmation_policy_version);

--
-- Name: evm_sweep_erc20_balance_observations uq_evm_sweep_erc20_observations_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT uq_evm_sweep_erc20_observations_identity UNIQUE (id, evm_sweep_item_id, blockchain_id);

--
-- Name: evm_sweep_erc20_plan_legs uq_evm_sweep_erc20_plan_legs_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT uq_evm_sweep_erc20_plan_legs_identity UNIQUE (id, erc20_plan_id);

--
-- Name: evm_sweep_erc20_plan_legs uq_evm_sweep_erc20_plan_legs_kind; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT uq_evm_sweep_erc20_plan_legs_kind UNIQUE (erc20_plan_id, kind);

--
-- Name: evm_sweep_erc20_plan_legs uq_evm_sweep_erc20_plan_legs_ordinal; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT uq_evm_sweep_erc20_plan_legs_ordinal UNIQUE (erc20_plan_id, ordinal);

--
-- Name: evm_sweep_erc20_plans uq_evm_sweep_erc20_plans_execution_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT uq_evm_sweep_erc20_plans_execution_identity UNIQUE (id, evm_sweep_item_id, blockchain_id, token_chain_asset_id, plan_generation);

--
-- Name: evm_sweep_erc20_plans uq_evm_sweep_erc20_plans_generation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT uq_evm_sweep_erc20_plans_generation UNIQUE (evm_sweep_item_id, plan_generation);

--
-- Name: evm_sweep_erc20_plans uq_evm_sweep_erc20_plans_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT uq_evm_sweep_erc20_plans_identity UNIQUE (id, blockchain_id);

--
-- Name: evm_sweep_erc20_plans uq_evm_sweep_erc20_plans_observation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT uq_evm_sweep_erc20_plans_observation UNIQUE (erc20_balance_observation_id);

--
-- Name: evm_sweep_fee_reservations uq_evm_sweep_fee_res_execution_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT uq_evm_sweep_fee_res_execution_identity UNIQUE (id, evm_sweep_item_id, project_id, blockchain_id);

--
-- Name: evm_sweep_fee_reservations uq_evm_sweep_fee_reservations_item; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT uq_evm_sweep_fee_reservations_item UNIQUE (evm_sweep_item_id);

--
-- Name: evm_sweep_fee_reservations uq_evm_sweep_fee_reservations_settlement; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT uq_evm_sweep_fee_reservations_settlement UNIQUE (settlement_posting_id);

--
-- Name: evm_sweep_fee_settlements uq_evm_sweep_fee_settlements_execution; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_settlements
    ADD CONSTRAINT uq_evm_sweep_fee_settlements_execution UNIQUE (evm_sweep_leg_execution_id);

--
-- Name: evm_sweep_fee_settlements uq_evm_sweep_fee_settlements_posting; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_settlements
    ADD CONSTRAINT uq_evm_sweep_fee_settlements_posting UNIQUE (project_asset_posting_id);

--
-- Name: evm_sweep_items uq_evm_sweep_items_execution_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT uq_evm_sweep_items_execution_identity UNIQUE (id, session_id, project_id, blockchain_id, chain_asset_id);

--
-- Name: evm_sweep_items uq_evm_sweep_items_id_blockchain; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT uq_evm_sweep_items_id_blockchain UNIQUE (id, blockchain_id);

--
-- Name: evm_sweep_items uq_evm_sweep_items_id_network_asset; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT uq_evm_sweep_items_id_network_asset UNIQUE (id, blockchain_id, chain_asset_id);

--
-- Name: evm_sweep_items uq_evm_sweep_items_id_project_network; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT uq_evm_sweep_items_id_project_network UNIQUE (id, project_id, blockchain_id);

--
-- Name: evm_sweep_items uq_evm_sweep_items_session_wallet; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT uq_evm_sweep_items_session_wallet UNIQUE (session_id, deposit_wallet_id);

--
-- Name: evm_sweep_leg_executions uq_evm_sweep_leg_executions_fee_leg; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT uq_evm_sweep_leg_executions_fee_leg UNIQUE (fee_reservation_id, leg_ordinal);

--
-- Name: evm_sweep_leg_executions uq_evm_sweep_leg_executions_item_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT uq_evm_sweep_leg_executions_item_identity UNIQUE (id, evm_sweep_item_id, blockchain_id);

--
-- Name: evm_sweep_leg_executions uq_evm_sweep_leg_executions_network_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT uq_evm_sweep_leg_executions_network_identity UNIQUE (id, blockchain_id);

--
-- Name: evm_sweep_leg_executions uq_evm_sweep_leg_executions_plan_leg; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT uq_evm_sweep_leg_executions_plan_leg UNIQUE (evm_sweep_item_id, plan_generation, leg_ordinal);

--
-- Name: evm_sweep_leg_executions uq_evm_sweep_leg_executions_project_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT uq_evm_sweep_leg_executions_project_identity UNIQUE (id, project_id, blockchain_id);

--
-- Name: evm_sweep_native_plans uq_evm_sweep_native_execution_plan; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_native_plans
    ADD CONSTRAINT uq_evm_sweep_native_execution_plan UNIQUE (id, evm_sweep_item_id, blockchain_id, chain_asset_id, plan_generation, source_address, destination_address);

--
-- Name: evm_sweep_native_plans uq_evm_sweep_native_plans_generation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_native_plans
    ADD CONSTRAINT uq_evm_sweep_native_plans_generation UNIQUE (evm_sweep_item_id, plan_generation);

--
-- Name: evm_sweep_native_plans uq_evm_sweep_native_plans_observation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_native_plans
    ADD CONSTRAINT uq_evm_sweep_native_plans_observation UNIQUE (balance_observation_id);

--
-- Name: evm_sweep_nonce_allocations uq_evm_sweep_nonce_allocations_execution_generation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT uq_evm_sweep_nonce_allocations_execution_generation UNIQUE (evm_sweep_leg_execution_id, generation);

--
-- Name: evm_sweep_nonce_allocations uq_evm_sweep_nonce_allocations_fence; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT uq_evm_sweep_nonce_allocations_fence UNIQUE (nonce_state_id, allocation_fencing_token);

--
-- Name: evm_sweep_nonce_allocations uq_evm_sweep_nonce_allocations_generation_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT uq_evm_sweep_nonce_allocations_generation_identity UNIQUE (id, evm_sweep_leg_execution_id, blockchain_id, generation);

--
-- Name: evm_sweep_nonce_allocations uq_evm_sweep_nonce_allocations_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT uq_evm_sweep_nonce_allocations_identity UNIQUE (id, evm_sweep_leg_execution_id, blockchain_id);

--
-- Name: evm_sweep_nonce_allocations uq_evm_sweep_nonce_allocations_nonce; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT uq_evm_sweep_nonce_allocations_nonce UNIQUE (nonce_state_id, nonce);

--
-- Name: evm_sweep_reconciliation_cases uq_evm_sweep_reconciliation_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT uq_evm_sweep_reconciliation_identity UNIQUE (id, signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id);

--
-- Name: evm_sweep_reconciliation_cases uq_evm_sweep_reconciliation_intent; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT uq_evm_sweep_reconciliation_intent UNIQUE (signed_transaction_intent_id);

--
-- Name: evm_sweep_sessions uq_evm_sweep_sessions_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_sessions
    ADD CONSTRAINT uq_evm_sweep_sessions_identity UNIQUE (id, project_id, blockchain_id, chain_asset_id);

--
-- Name: evm_sweep_sessions uq_evm_sweep_sessions_request; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_sessions
    ADD CONSTRAINT uq_evm_sweep_sessions_request UNIQUE (project_id, request_token);

--
-- Name: evm_sweep_signed_transaction_intents uq_evm_sweep_signed_intents_allocation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT uq_evm_sweep_signed_intents_allocation UNIQUE (evm_sweep_nonce_allocation_id);

--
-- Name: evm_sweep_signed_transaction_intents uq_evm_sweep_signed_intents_execution_generation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT uq_evm_sweep_signed_intents_execution_generation UNIQUE (evm_sweep_leg_execution_id, signing_generation);

--
-- Name: evm_sweep_signed_transaction_intents uq_evm_sweep_signed_intents_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT uq_evm_sweep_signed_intents_identity UNIQUE (id, evm_sweep_leg_execution_id, blockchain_id);

--
-- Name: evm_sweep_signed_transaction_intents uq_evm_sweep_signed_intents_network_bytes; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT uq_evm_sweep_signed_intents_network_bytes UNIQUE (blockchain_id, signed_transaction_sha256);

--
-- Name: evm_sweep_signed_transaction_intents uq_evm_sweep_signed_intents_network_hash; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT uq_evm_sweep_signed_intents_network_hash UNIQUE (blockchain_id, tx_hash);

--
-- Name: evm_sweep_transaction_links uq_evm_sweep_transaction_links_execution; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT uq_evm_sweep_transaction_links_execution UNIQUE (evm_sweep_leg_execution_id);

--
-- Name: evm_sweep_transaction_links uq_evm_sweep_transaction_links_intent; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT uq_evm_sweep_transaction_links_intent UNIQUE (signed_transaction_intent_id);

--
-- Name: evm_sweep_transaction_links uq_evm_sweep_transaction_links_transaction; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT uq_evm_sweep_transaction_links_transaction UNIQUE (chain_transaction_id, blockchain_id);

--
-- Name: history_backfill_jobs uq_history_backfill_job_generation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.history_backfill_jobs
    ADD CONSTRAINT uq_history_backfill_job_generation UNIQUE (project_id, wallet_id, provider, stream, generation);

--
-- Name: history_backfill_jobs uq_history_backfill_jobs_id_deposit_blockchain; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.history_backfill_jobs
    ADD CONSTRAINT uq_history_backfill_jobs_id_deposit_blockchain UNIQUE (id, deposit_wallet_id, blockchain_id);

--
-- Name: idempotency_keys uq_idempotency_keys_project_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.idempotency_keys
    ADD CONSTRAINT uq_idempotency_keys_project_key UNIQUE (project_id, idempotency_key);

--
-- Name: outbound_broadcast_attempts uq_outbound_broadcast_attempt_number; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_broadcast_attempts
    ADD CONSTRAINT uq_outbound_broadcast_attempt_number UNIQUE (signed_transaction_intent_id, attempt_number);

--
-- Name: outbound_broadcast_attempts uq_outbound_broadcast_attempts_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_broadcast_attempts
    ADD CONSTRAINT uq_outbound_broadcast_attempts_identity UNIQUE (id, signed_transaction_intent_id);

--
-- Name: outbound_canonical_reorg_account_fences uq_outbound_canonical_reorg_account_fence_purpose; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_account_fences
    ADD CONSTRAINT uq_outbound_canonical_reorg_account_fence_purpose UNIQUE (case_id, purpose);

--
-- Name: outbound_canonical_reorg_cases uq_outbound_canonical_reorg_case_generation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT uq_outbound_canonical_reorg_case_generation UNIQUE (withdrawal_id, generation);

--
-- Name: outbound_canonical_reorg_cases uq_outbound_canonical_reorg_case_scope; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT uq_outbound_canonical_reorg_case_scope UNIQUE (id, project_id, blockchain_id);

--
-- Name: outbound_canonical_reorg_posting_links uq_outbound_canonical_reorg_posting_link; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_posting_links
    ADD CONSTRAINT uq_outbound_canonical_reorg_posting_link UNIQUE (posting_id);

--
-- Name: outbound_reconciliation_cases uq_outbound_reconciliation_attempt_owner; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_reconciliation_cases
    ADD CONSTRAINT uq_outbound_reconciliation_attempt_owner UNIQUE (id, signed_transaction_intent_id, withdrawal_id, blockchain_id);

--
-- Name: outbound_reconciliation_cases uq_outbound_reconciliation_generation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_reconciliation_cases
    ADD CONSTRAINT uq_outbound_reconciliation_generation UNIQUE (signed_transaction_intent_id, generation);

--
-- Name: project_asset_accounts uq_project_asset_accounts_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_accounts
    ADD CONSTRAINT uq_project_asset_accounts_identity UNIQUE (id, project_id, blockchain_id, chain_asset_id);

--
-- Name: project_asset_accounts uq_project_asset_accounts_project_asset; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_accounts
    ADD CONSTRAINT uq_project_asset_accounts_project_asset UNIQUE (project_id, chain_asset_id);

--
-- Name: project_asset_postings uq_project_asset_postings_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_postings
    ADD CONSTRAINT uq_project_asset_postings_identity UNIQUE (id, project_asset_account_id, withdrawal_id);

--
-- Name: signed_transaction_intents uq_signed_transaction_intents_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.signed_transaction_intents
    ADD CONSTRAINT uq_signed_transaction_intents_identity UNIQUE (id, withdrawal_id, blockchain_id);

--
-- Name: signed_transaction_intents uq_signed_transaction_intents_network_bytes; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.signed_transaction_intents
    ADD CONSTRAINT uq_signed_transaction_intents_network_bytes UNIQUE (blockchain_id, signed_transaction_sha256);

--
-- Name: signed_transaction_intents uq_signed_transaction_intents_network_hash; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.signed_transaction_intents
    ADD CONSTRAINT uq_signed_transaction_intents_network_hash UNIQUE (blockchain_id, tx_hash);

--
-- Name: signed_transaction_intents uq_signed_transaction_intents_withdrawal_generation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.signed_transaction_intents
    ADD CONSTRAINT uq_signed_transaction_intents_withdrawal_generation UNIQUE (withdrawal_id, signing_generation);

--
-- Name: solana_sweep_transaction_intents uq_solana_sweep_transaction_intents_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.solana_sweep_transaction_intents
    ADD CONSTRAINT uq_solana_sweep_transaction_intents_identity UNIQUE (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id);

--
-- Name: solana_transaction_intents uq_solana_transaction_intents_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.solana_transaction_intents
    ADD CONSTRAINT uq_solana_transaction_intents_identity UNIQUE (signed_transaction_intent_id, withdrawal_id, blockchain_id);

--
-- Name: tron_sweep_transaction_intents uq_tron_sweep_transaction_intents_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.tron_sweep_transaction_intents
    ADD CONSTRAINT uq_tron_sweep_transaction_intents_identity UNIQUE (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id);

--
-- Name: tron_transaction_intents uq_tron_transaction_intents_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.tron_transaction_intents
    ADD CONSTRAINT uq_tron_transaction_intents_identity UNIQUE (signed_transaction_intent_id, withdrawal_id, blockchain_id);

--
-- Name: webhook_deliveries uq_webhook_deliveries_event_endpoint_generation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.webhook_deliveries
    ADD CONSTRAINT uq_webhook_deliveries_event_endpoint_generation UNIQUE (outbox_event_id, webhook_endpoint_id, replay_generation);

--
-- Name: webhook_endpoints uq_webhook_endpoints_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.webhook_endpoints
    ADD CONSTRAINT uq_webhook_endpoints_identity UNIQUE (id, project_id);

--
-- Name: webhook_endpoints uq_webhook_endpoints_project_url; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.webhook_endpoints
    ADD CONSTRAINT uq_webhook_endpoints_project_url UNIQUE (project_id, url);

--
-- Name: withdrawal_reservations uq_withdrawal_reservations_generation; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawal_reservations
    ADD CONSTRAINT uq_withdrawal_reservations_generation UNIQUE (withdrawal_id, purpose, generation);

--
-- Name: withdrawals uq_withdrawals_id_blockchain; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawals
    ADD CONSTRAINT uq_withdrawals_id_blockchain UNIQUE (id, blockchain_id);

--
-- Name: xrpl_sweep_transaction_intents uq_xrpl_sweep_transaction_intents_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_sweep_transaction_intents
    ADD CONSTRAINT uq_xrpl_sweep_transaction_intents_identity UNIQUE (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id);

--
-- Name: xrpl_transaction_intents uq_xrpl_transaction_intents_identity; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_transaction_intents
    ADD CONSTRAINT uq_xrpl_transaction_intents_identity UNIQUE (signed_transaction_intent_id, withdrawal_id, blockchain_id);

--
-- Name: utxos utxos_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.utxos
    ADD CONSTRAINT utxos_pkey PRIMARY KEY (id);

--
-- Name: wallet_meta wallet_meta_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.wallet_meta
    ADD CONSTRAINT wallet_meta_pkey PRIMARY KEY (id);

--
-- Name: wallet_sync_cursors wallet_sync_cursors_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.wallet_sync_cursors
    ADD CONSTRAINT wallet_sync_cursors_pkey PRIMARY KEY (id);

--
-- Name: wallets wallets_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.wallets
    ADD CONSTRAINT wallets_pkey PRIMARY KEY (id);

--
-- Name: webhook_deliveries webhook_deliveries_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_pkey PRIMARY KEY (id);

--
-- Name: webhook_endpoints webhook_endpoints_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.webhook_endpoints
    ADD CONSTRAINT webhook_endpoints_pkey PRIMARY KEY (id);

--
-- Name: withdrawal_reservations withdrawal_reservations_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawal_reservations
    ADD CONSTRAINT withdrawal_reservations_pkey PRIMARY KEY (id);

--
-- Name: withdrawal_reservations withdrawal_reservations_reservation_token_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawal_reservations
    ADD CONSTRAINT withdrawal_reservations_reservation_token_key UNIQUE (reservation_token);

--
-- Name: withdrawal_reservations withdrawal_reservations_settlement_posting_id_key; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawal_reservations
    ADD CONSTRAINT withdrawal_reservations_settlement_posting_id_key UNIQUE (settlement_posting_id);

--
-- Name: withdrawals withdrawals_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawals
    ADD CONSTRAINT withdrawals_pkey PRIMARY KEY (id);

--
-- Name: xrpl_sweep_account_reserves xrpl_sweep_account_reserves_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_sweep_account_reserves
    ADD CONSTRAINT xrpl_sweep_account_reserves_pkey PRIMARY KEY (balance_observation_id);

--
-- Name: xrpl_sweep_transaction_intents xrpl_sweep_transaction_intents_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_sweep_transaction_intents
    ADD CONSTRAINT xrpl_sweep_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);

--
-- Name: xrpl_transaction_intents xrpl_transaction_intents_pkey; Type: CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_transaction_intents
    ADD CONSTRAINT xrpl_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);

--
-- Name: api_keys api_keys_identity_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER api_keys_identity_immutable BEFORE UPDATE ON public.api_keys FOR EACH ROW EXECUTE FUNCTION public.protect_api_key_identity();

--
-- Name: asset_allowlist_revisions asset_allowlist_revisions_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER asset_allowlist_revisions_immutable BEFORE DELETE OR UPDATE ON public.asset_allowlist_revisions FOR EACH ROW EXECUTE FUNCTION public.reject_asset_allowlist_revision_mutation();

--
-- Name: audit_events audit_events_append_only; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER audit_events_append_only BEFORE DELETE OR UPDATE ON public.audit_events FOR EACH ROW EXECUTE FUNCTION public.reject_audit_event_mutation();

--
-- Name: audit_events audit_events_console_namespace; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER audit_events_console_namespace BEFORE INSERT ON public.audit_events FOR EACH ROW EXECUTE FUNCTION public.enforce_console_audit_namespace();

--
-- Name: bitcoin_utxo_reservations bitcoin_reservations_reject_signed_release; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER bitcoin_reservations_reject_signed_release BEFORE UPDATE ON public.bitcoin_utxo_reservations FOR EACH ROW EXECUTE FUNCTION public.reject_release_of_signed_bitcoin_reservation();

--
-- Name: bitcoin_sweep_broadcast_attempts bitcoin_sweep_broadcast_attempts_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER bitcoin_sweep_broadcast_attempts_identity_guard BEFORE DELETE OR UPDATE ON public.bitcoin_sweep_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_sweep_broadcast_attempt();

--
-- Name: bitcoin_sweep_broadcast_attempts bitcoin_sweep_broadcast_attempts_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER bitcoin_sweep_broadcast_attempts_insert_guard BEFORE INSERT ON public.bitcoin_sweep_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt();

--
-- Name: bitcoin_sweep_intents bitcoin_sweep_intents_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER bitcoin_sweep_intents_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_sweep_intents FOR EACH ROW EXECUTE FUNCTION public.reject_bitcoin_sweep_intent_mutation();

--
-- Name: bitcoin_sweep_intents bitcoin_sweep_intents_validate; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER bitcoin_sweep_intents_validate BEFORE INSERT ON public.bitcoin_sweep_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_bitcoin_sweep_intent();

--
-- Name: bitcoin_sweep_runs bitcoin_sweep_runs_validate_reservation; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER bitcoin_sweep_runs_validate_reservation BEFORE INSERT OR UPDATE ON public.bitcoin_sweep_runs FOR EACH ROW EXECUTE FUNCTION public.validate_bitcoin_sweep_run_reservation();

--
-- Name: bitcoin_sweep_transaction_links bitcoin_sweep_transaction_links_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER bitcoin_sweep_transaction_links_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_sweep_transaction_links FOR EACH ROW EXECUTE FUNCTION public.reject_bitcoin_sweep_link_mutation();

--
-- Name: bitcoin_transaction_intents bitcoin_transaction_intents_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER bitcoin_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_bitcoin_transaction_intent_mutation();

--
-- Name: bitcoin_transaction_intents bitcoin_transaction_intents_validate; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER bitcoin_transaction_intents_validate BEFORE INSERT ON public.bitcoin_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_bitcoin_transaction_intent();

--
-- Name: bitcoin_utxo_ingestion_cursors bitcoin_utxo_ingestion_cursors_protect; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER bitcoin_utxo_ingestion_cursors_protect BEFORE UPDATE ON public.bitcoin_utxo_ingestion_cursors FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_utxo_cursor();

--
-- Name: blockchains blockchains_codec_identity_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER blockchains_codec_identity_immutable BEFORE UPDATE ON public.blockchains FOR EACH ROW EXECUTE FUNCTION public.reject_blockchain_codec_identity_mutation();

--
-- Name: chain_assets chain_assets_identity_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER chain_assets_identity_immutable BEFORE DELETE OR UPDATE ON public.chain_assets FOR EACH ROW EXECUTE FUNCTION public.reject_chain_asset_identity_mutation();

--
-- Name: chain_assets chain_assets_xrpl_issuer_is_approved; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER chain_assets_xrpl_issuer_is_approved BEFORE INSERT ON public.chain_assets FOR EACH ROW EXECUTE FUNCTION public.validate_xrpl_issued_asset_issuer();

--
-- Name: chain_blocks chain_blocks_confirmation_links_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER chain_blocks_confirmation_links_guard AFTER UPDATE ON public.chain_blocks DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_chain_block_confirmation_links();

--
-- Name: chain_event_observations chain_event_observations_identity_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER chain_event_observations_identity_immutable BEFORE UPDATE ON public.chain_event_observations FOR EACH ROW EXECUTE FUNCTION public.protect_chain_event_observation_identity();

--
-- Name: chain_ingest_conflicts chain_ingest_conflicts_identity_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER chain_ingest_conflicts_identity_immutable BEFORE UPDATE ON public.chain_ingest_conflicts FOR EACH ROW EXECUTE FUNCTION public.protect_chain_ingest_conflict_identity();

--
-- Name: chain_runtime_identities chain_runtime_identities_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER chain_runtime_identities_immutable BEFORE DELETE OR UPDATE ON public.chain_runtime_identities FOR EACH ROW EXECUTE FUNCTION public.reject_chain_runtime_identity_mutation();

--
-- Name: chain_signer_bindings chain_signer_bindings_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER chain_signer_bindings_immutable BEFORE DELETE OR UPDATE ON public.chain_signer_bindings FOR EACH ROW EXECUTE FUNCTION public.reject_chain_signer_binding_mutation();

--
-- Name: chain_transactions chain_transactions_canonicality_generation_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER chain_transactions_canonicality_generation_guard BEFORE INSERT OR UPDATE OF state, canonicality_generation ON public.chain_transactions FOR EACH ROW EXECUTE FUNCTION public.assign_chain_transaction_canonicality_generation();

--
-- Name: chain_transactions chain_transactions_receipt_outcome_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER chain_transactions_receipt_outcome_guard BEFORE UPDATE OF succeeded ON public.chain_transactions FOR EACH ROW EXECUTE FUNCTION public.protect_chain_transaction_receipt_outcome();

--
-- Name: chain_transactions chain_transactions_snapshot_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER chain_transactions_snapshot_guard BEFORE INSERT OR UPDATE ON public.chain_transactions FOR EACH ROW EXECUTE FUNCTION public.validate_chain_transaction_snapshot();

--
-- Name: chains chains_codec_identity_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER chains_codec_identity_immutable BEFORE UPDATE ON public.chains FOR EACH ROW EXECUTE FUNCTION public.reject_chain_codec_identity_mutation();

--
-- Name: confirmation_policies confirmation_policies_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER confirmation_policies_immutable BEFORE DELETE OR UPDATE ON public.confirmation_policies FOR EACH ROW EXECUTE FUNCTION public.reject_confirmation_policy_mutation();

--
-- Name: deposit_wallet_requested_assets deposit_requested_assets_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER deposit_requested_assets_immutable BEFORE DELETE OR UPDATE ON public.deposit_wallet_requested_assets FOR EACH ROW EXECUTE FUNCTION public.reject_deposit_requested_asset_mutation();

--
-- Name: deposit_wallet_requested_assets deposit_requested_assets_state_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER deposit_requested_assets_state_guard BEFORE INSERT ON public.deposit_wallet_requested_assets FOR EACH ROW EXECUTE FUNCTION public.validate_deposit_requested_asset_state();

--
-- Name: deposit_wallets deposit_wallets_attachment_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER deposit_wallets_attachment_guard BEFORE INSERT OR UPDATE OF wallet_id, blockchain_id, address ON public.deposit_wallets FOR EACH ROW EXECUTE FUNCTION public.validate_deposit_wallet_attachment();

--
-- Name: deposit_wallets deposit_wallets_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER deposit_wallets_identity_guard BEFORE UPDATE ON public.deposit_wallets FOR EACH ROW EXECUTE FUNCTION public.protect_deposit_wallet_identity();

--
-- Name: evm_account_nonce_states evm_account_nonce_states_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_account_nonce_states_identity_guard BEFORE DELETE OR UPDATE ON public.evm_account_nonce_states FOR EACH ROW EXECUTE FUNCTION public.protect_evm_nonce_state();

--
-- Name: evm_account_nonce_states evm_account_nonce_states_network_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_account_nonce_states_network_guard BEFORE INSERT OR UPDATE OF blockchain_id ON public.evm_account_nonce_states FOR EACH ROW EXECUTE FUNCTION public.validate_evm_nonce_state_network();

--
-- Name: evm_nonce_allocations evm_nonce_allocations_allocator; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_nonce_allocations_allocator BEFORE INSERT ON public.evm_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.allocate_evm_account_nonce();

--
-- Name: evm_nonce_allocations evm_nonce_allocations_cross_family_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_nonce_allocations_cross_family_guard BEFORE INSERT ON public.evm_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.guard_evm_outbound_nonce_family();

--
-- Name: evm_nonce_allocations evm_nonce_allocations_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_nonce_allocations_identity_guard BEFORE DELETE OR UPDATE ON public.evm_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.protect_evm_nonce_allocation();

--
-- Name: evm_sweep_nonce_allocations evm_sweep_allocations_broadcast_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_allocations_broadcast_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_nonce_allocations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

--
-- Name: evm_sweep_broadcast_attempts evm_sweep_attempts_broadcast_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_attempts_broadcast_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_broadcast_attempts DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

--
-- Name: evm_sweep_balance_observations evm_sweep_balance_observations_chain_identity; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_balance_observations_chain_identity BEFORE INSERT ON public.evm_sweep_balance_observations FOR EACH ROW EXECUTE FUNCTION public.assert_sweep_chain_identity_pairing();

--
-- Name: evm_sweep_balance_observations evm_sweep_balance_observations_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_balance_observations_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_balance_observations FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_balance_observation_mutation();

--
-- Name: evm_sweep_broadcast_attempts evm_sweep_broadcast_attempts_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_broadcast_attempts_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_broadcast_attempt();

--
-- Name: evm_sweep_broadcast_attempts evm_sweep_broadcast_attempts_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_broadcast_attempts_insert_guard BEFORE INSERT ON public.evm_sweep_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_broadcast_attempt();

--
-- Name: evm_sweep_canonical_reorg_account_fences evm_sweep_canonical_reorg_account_fences_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_canonical_reorg_account_fences_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_canonical_reorg_account_fences FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_canonical_reorg_account_fence_mutation();

--
-- Name: evm_sweep_canonical_reorg_account_fences evm_sweep_canonical_reorg_account_fences_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_canonical_reorg_account_fences_insert_guard BEFORE INSERT ON public.evm_sweep_canonical_reorg_account_fences FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence();

--
-- Name: evm_sweep_canonical_reorg_cases evm_sweep_canonical_reorg_cases_fence_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_canonical_reorg_cases_fence_guard AFTER INSERT OR UPDATE ON public.evm_sweep_canonical_reorg_cases DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences();

--
-- Name: evm_sweep_canonical_reorg_cases evm_sweep_canonical_reorg_cases_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_canonical_reorg_cases_identity_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_canonical_reorg_cases FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_canonical_reorg_case();

--
-- Name: evm_sweep_canonical_reorg_cases evm_sweep_canonical_reorg_cases_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_canonical_reorg_cases_insert_guard BEFORE INSERT ON public.evm_sweep_canonical_reorg_cases FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_canonical_reorg_case();

--
-- Name: evm_sweep_erc20_balance_observations evm_sweep_erc20_balance_observations_chain_identity; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_erc20_balance_observations_chain_identity BEFORE INSERT ON public.evm_sweep_erc20_balance_observations FOR EACH ROW EXECUTE FUNCTION public.assert_sweep_chain_identity_pairing();

--
-- Name: evm_sweep_erc20_balance_observations evm_sweep_erc20_balance_observations_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_erc20_balance_observations_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_erc20_balance_observations FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_erc20_balance_observation_mutation();

--
-- Name: evm_sweep_erc20_plan_legs evm_sweep_erc20_plan_legs_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_erc20_plan_legs_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_erc20_plan_legs FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_erc20_plan_leg_mutation();

--
-- Name: evm_sweep_erc20_plan_legs evm_sweep_erc20_plan_legs_reservation_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_erc20_plan_legs_reservation_consistency AFTER INSERT ON public.evm_sweep_erc20_plan_legs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

--
-- Name: evm_sweep_erc20_plans evm_sweep_erc20_plans_chain_identity; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_erc20_plans_chain_identity BEFORE INSERT ON public.evm_sweep_erc20_plans FOR EACH ROW EXECUTE FUNCTION public.assert_sweep_chain_identity_pairing();

--
-- Name: evm_sweep_erc20_plans evm_sweep_erc20_plans_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_erc20_plans_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_erc20_plans FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_erc20_plan_mutation();

--
-- Name: evm_sweep_erc20_plans evm_sweep_erc20_plans_reservation_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_erc20_plans_reservation_consistency AFTER INSERT ON public.evm_sweep_erc20_plans DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

--
-- Name: evm_sweep_leg_executions evm_sweep_executions_broadcast_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_executions_broadcast_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_leg_executions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

--
-- Name: evm_sweep_fee_reservations evm_sweep_fee_reservations_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_fee_reservations_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_fee_reservations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

--
-- Name: evm_sweep_fee_reservations evm_sweep_fee_reservations_execution_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_fee_reservations_execution_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_fee_reservations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_execution_parent_consistency();

--
-- Name: evm_sweep_fee_reservations evm_sweep_fee_reservations_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_fee_reservations_insert_guard BEFORE INSERT ON public.evm_sweep_fee_reservations FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_fee_reservation();

--
-- Name: evm_sweep_fee_reservations evm_sweep_fee_reservations_lifecycle_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_fee_reservations_lifecycle_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_fee_reservations FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_fee_reservation();

--
-- Name: evm_sweep_fee_settlements evm_sweep_fee_settlements_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_fee_settlements_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evm_sweep_fee_settlements FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_fee_settlement();

--
-- Name: evm_sweep_signed_transaction_intents evm_sweep_intents_broadcast_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_intents_broadcast_consistency AFTER INSERT ON public.evm_sweep_signed_transaction_intents DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

--
-- Name: evm_sweep_items evm_sweep_items_execution_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_items_execution_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_items DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_execution_parent_consistency();

--
-- Name: evm_sweep_items evm_sweep_items_pre_sign_lifecycle_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_items_pre_sign_lifecycle_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_items FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle();

--
-- Name: evm_sweep_items evm_sweep_items_reservation_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_items_reservation_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_items DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

--
-- Name: evm_sweep_leg_executions evm_sweep_leg_executions_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_leg_executions_insert_guard BEFORE INSERT ON public.evm_sweep_leg_executions FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_leg_execution();

--
-- Name: evm_sweep_leg_executions evm_sweep_leg_executions_lifecycle_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_leg_executions_lifecycle_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_leg_executions FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_leg_execution();

--
-- Name: evm_sweep_leg_executions evm_sweep_leg_executions_parent_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_leg_executions_parent_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_leg_executions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_execution_parent_consistency();

--
-- Name: evm_sweep_native_plans evm_sweep_native_plans_chain_identity; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_native_plans_chain_identity BEFORE INSERT ON public.evm_sweep_native_plans FOR EACH ROW EXECUTE FUNCTION public.assert_sweep_chain_identity_pairing();

--
-- Name: evm_sweep_native_plans evm_sweep_native_plans_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_native_plans_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_native_plans FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_native_plan_mutation();

--
-- Name: evm_sweep_native_plans evm_sweep_native_plans_reservation_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_native_plans_reservation_consistency AFTER INSERT ON public.evm_sweep_native_plans DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

--
-- Name: evm_sweep_native_plans evm_sweep_native_plans_xrpl_reserve; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_native_plans_xrpl_reserve BEFORE INSERT ON public.evm_sweep_native_plans FOR EACH ROW EXECUTE FUNCTION public.enforce_xrpl_sweep_native_plan_reserve();

--
-- Name: evm_sweep_nonce_allocations evm_sweep_nonce_allocations_allocator; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_nonce_allocations_allocator BEFORE INSERT ON public.evm_sweep_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.allocate_evm_sweep_account_nonce();

--
-- Name: evm_sweep_nonce_allocations evm_sweep_nonce_allocations_cross_family_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_nonce_allocations_cross_family_guard BEFORE INSERT ON public.evm_sweep_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.guard_evm_outbound_nonce_family();

--
-- Name: evm_sweep_nonce_allocations evm_sweep_nonce_allocations_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_nonce_allocations_identity_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_nonce_allocations FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_nonce_allocation();

--
-- Name: evm_sweep_reconciliation_cases evm_sweep_reconciliation_broadcast_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_reconciliation_broadcast_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_reconciliation_cases DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_broadcast_state_consistency();

--
-- Name: evm_sweep_reconciliation_cases evm_sweep_reconciliation_cases_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_reconciliation_cases_insert_guard BEFORE INSERT ON public.evm_sweep_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_reconciliation_case();

--
-- Name: evm_sweep_reconciliation_cases evm_sweep_reconciliation_lifecycle_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_reconciliation_lifecycle_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_reconciliation_case();

--
-- Name: evm_sweep_sessions evm_sweep_sessions_execution_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_sessions_execution_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_sessions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_execution_parent_consistency();

--
-- Name: evm_sweep_sessions evm_sweep_sessions_pre_sign_lifecycle_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_sessions_pre_sign_lifecycle_guard BEFORE DELETE OR UPDATE ON public.evm_sweep_sessions FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle();

--
-- Name: evm_sweep_sessions evm_sweep_sessions_reservation_consistency; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER evm_sweep_sessions_reservation_consistency AFTER INSERT OR UPDATE ON public.evm_sweep_sessions DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.check_evm_sweep_reservation_consistency();

--
-- Name: evm_sweep_signed_transaction_intents evm_sweep_signed_intents_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_signed_intents_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_signed_intent_mutation();

--
-- Name: evm_sweep_signed_transaction_intents evm_sweep_signed_intents_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_signed_intents_insert_guard BEFORE INSERT ON public.evm_sweep_signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_signed_intent();

--
-- Name: evm_sweep_transaction_links evm_sweep_transaction_links_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_transaction_links_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_transaction_links FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_transaction_link_mutation();

--
-- Name: evm_sweep_transaction_links evm_sweep_transaction_links_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER evm_sweep_transaction_links_insert_guard BEFORE INSERT ON public.evm_sweep_transaction_links FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_transaction_link();

--
-- Name: blockchains fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.blockchains FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: chain_asset_states fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.chain_asset_states FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: chain_assets fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.chain_assets FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: chain_blocks fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.chain_blocks FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: chain_runtime_identities fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.chain_runtime_identities FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: chain_signer_bindings fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.chain_signer_bindings FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: chain_sync_checkpoints fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.chain_sync_checkpoints FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: chains fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.chains FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: confirmation_policies fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.confirmation_policies FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: confirmation_policy_heads fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.confirmation_policy_heads FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: deposit_wallet_requested_assets fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.deposit_wallet_requested_assets FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: deposit_wallets fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.deposit_wallets FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: evm_sweep_balance_observations fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.evm_sweep_balance_observations FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: evm_sweep_erc20_balance_observations fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.evm_sweep_erc20_balance_observations FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: evm_sweep_erc20_plan_legs fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.evm_sweep_erc20_plan_legs FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: evm_sweep_erc20_plans fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.evm_sweep_erc20_plans FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: evm_sweep_native_plans fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.evm_sweep_native_plans FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: project_asset_accounts fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.project_asset_accounts FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: projects fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.projects FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: wallet_meta fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.wallet_meta FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: wallets fiatless_sweep_writer_lock_ticket_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard BEFORE UPDATE ON public.wallets FOR EACH STATEMENT EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update();

--
-- Name: history_backfill_job_assets history_backfill_job_assets_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER history_backfill_job_assets_immutable BEFORE DELETE OR UPDATE ON public.history_backfill_job_assets FOR EACH ROW EXECUTE FUNCTION public.reject_history_backfill_job_asset_mutation();

--
-- Name: history_backfill_jobs history_backfill_jobs_deposit_wallet_identity; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER history_backfill_jobs_deposit_wallet_identity BEFORE INSERT OR UPDATE ON public.history_backfill_jobs FOR EACH ROW EXECUTE FUNCTION public.enforce_history_backfill_deposit_wallet_identity();

--
-- Name: history_backfill_jobs history_backfill_jobs_identity_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER history_backfill_jobs_identity_immutable BEFORE UPDATE ON public.history_backfill_jobs FOR EACH ROW EXECUTE FUNCTION public.protect_history_backfill_job_identity();

--
-- Name: history_backfill_jobs history_backfill_jobs_require_assets; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER history_backfill_jobs_require_assets AFTER INSERT OR UPDATE ON public.history_backfill_jobs DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_history_backfill_job_asset_snapshot();

--
-- Name: history_backfill_jobs history_backfill_jobs_wallet_blockchain; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER history_backfill_jobs_wallet_blockchain BEFORE INSERT OR UPDATE OF wallet_id, blockchain_id ON public.history_backfill_jobs FOR EACH ROW EXECUTE FUNCTION public.enforce_history_backfill_wallet_blockchain();

--
-- Name: idempotency_keys idempotency_keys_identity_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER idempotency_keys_identity_immutable BEFORE UPDATE ON public.idempotency_keys FOR EACH ROW EXECUTE FUNCTION public.protect_idempotency_key_identity();

--
-- Name: outbound_broadcast_attempts outbound_broadcast_attempts_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER outbound_broadcast_attempts_identity_guard BEFORE DELETE OR UPDATE ON public.outbound_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.protect_outbound_broadcast_attempt();

--
-- Name: outbound_broadcast_attempts outbound_broadcast_attempts_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER outbound_broadcast_attempts_insert_guard BEFORE INSERT ON public.outbound_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_broadcast_attempt();

--
-- Name: outbound_canonical_reorg_account_fences outbound_canonical_reorg_account_fences_append_only; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER outbound_canonical_reorg_account_fences_append_only BEFORE DELETE OR UPDATE ON public.outbound_canonical_reorg_account_fences FOR EACH ROW EXECUTE FUNCTION public.reject_outbound_canonical_reorg_link_mutation();

--
-- Name: outbound_canonical_reorg_account_fences outbound_canonical_reorg_account_fences_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER outbound_canonical_reorg_account_fences_insert_guard BEFORE INSERT ON public.outbound_canonical_reorg_account_fences FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_canonical_reorg_account_fence();

--
-- Name: outbound_canonical_reorg_cases outbound_canonical_reorg_cases_fence_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER outbound_canonical_reorg_cases_fence_guard AFTER INSERT OR UPDATE ON public.outbound_canonical_reorg_cases DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_outbound_canonical_reorg_case_fences();

--
-- Name: outbound_canonical_reorg_cases outbound_canonical_reorg_cases_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER outbound_canonical_reorg_cases_identity_guard BEFORE DELETE OR UPDATE ON public.outbound_canonical_reorg_cases FOR EACH ROW EXECUTE FUNCTION public.protect_outbound_canonical_reorg_case();

--
-- Name: outbound_canonical_reorg_cases outbound_canonical_reorg_cases_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER outbound_canonical_reorg_cases_insert_guard BEFORE INSERT ON public.outbound_canonical_reorg_cases FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_canonical_reorg_case();

--
-- Name: outbound_canonical_reorg_posting_links outbound_canonical_reorg_posting_links_append_only; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER outbound_canonical_reorg_posting_links_append_only BEFORE DELETE OR UPDATE ON public.outbound_canonical_reorg_posting_links FOR EACH ROW EXECUTE FUNCTION public.reject_outbound_canonical_reorg_link_mutation();

--
-- Name: outbound_canonical_reorg_posting_links outbound_canonical_reorg_posting_links_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER outbound_canonical_reorg_posting_links_insert_guard BEFORE INSERT ON public.outbound_canonical_reorg_posting_links FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_canonical_reorg_posting_link();

--
-- Name: outbound_reconciliation_cases outbound_reconciliation_cases_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER outbound_reconciliation_cases_identity_guard BEFORE DELETE OR UPDATE ON public.outbound_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.protect_outbound_reconciliation_case();

--
-- Name: outbound_reconciliation_cases outbound_reconciliation_cases_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER outbound_reconciliation_cases_insert_guard BEFORE INSERT ON public.outbound_reconciliation_cases FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_reconciliation_case();

--
-- Name: outbox_events outbox_events_identity_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER outbox_events_identity_immutable BEFORE UPDATE ON public.outbox_events FOR EACH ROW EXECUTE FUNCTION public.protect_outbox_event_identity();

--
-- Name: project_asset_accounts project_asset_accounts_canonical_reorg_fence_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER project_asset_accounts_canonical_reorg_fence_guard AFTER INSERT OR UPDATE ON public.project_asset_accounts DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_outbound_canonical_reorg_account_state();

--
-- Name: project_asset_accounts project_asset_accounts_closure_disabled_v1; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER project_asset_accounts_closure_disabled_v1 BEFORE INSERT OR UPDATE ON public.project_asset_accounts FOR EACH ROW EXECUTE FUNCTION public.reject_project_asset_account_closure_v1();

--
-- Name: project_asset_accounts project_asset_accounts_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER project_asset_accounts_identity_guard BEFORE DELETE OR UPDATE ON public.project_asset_accounts FOR EACH ROW EXECUTE FUNCTION public.protect_project_asset_account();

--
-- Name: project_asset_postings project_asset_postings_account_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER project_asset_postings_account_guard BEFORE INSERT ON public.project_asset_postings FOR EACH ROW EXECUTE FUNCTION public.lock_project_asset_posting_account();

--
-- Name: project_asset_postings project_asset_postings_append_only; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER project_asset_postings_append_only BEFORE DELETE OR UPDATE ON public.project_asset_postings FOR EACH ROW EXECUTE FUNCTION public.reject_project_asset_posting_mutation();

--
-- Name: project_asset_postings project_asset_postings_reference_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER project_asset_postings_reference_guard AFTER INSERT ON public.project_asset_postings DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_project_asset_posting_reference();

--
-- Name: project_chain_transaction_roles project_chain_transaction_roles_compatibility_mirror; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER project_chain_transaction_roles_compatibility_mirror AFTER INSERT ON public.project_chain_transaction_roles FOR EACH ROW EXECUTE FUNCTION public.mirror_project_chain_transaction_compatibility();

--
-- Name: project_chain_transaction_roles project_chain_transaction_roles_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER project_chain_transaction_roles_immutable BEFORE DELETE OR UPDATE ON public.project_chain_transaction_roles FOR EACH ROW EXECUTE FUNCTION public.reject_project_chain_transaction_mutation();

--
-- Name: project_chain_transactions project_chain_transactions_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER project_chain_transactions_immutable BEFORE DELETE OR UPDATE ON public.project_chain_transactions FOR EACH ROW EXECUTE FUNCTION public.reject_project_chain_transaction_mutation();

--
-- Name: project_chain_transactions project_chain_transactions_role_mirror; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER project_chain_transactions_role_mirror AFTER INSERT ON public.project_chain_transactions FOR EACH ROW EXECUTE FUNCTION public.mirror_project_chain_transaction_role();

--
-- Name: signed_transaction_intents signed_transaction_intents_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER signed_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_signed_transaction_intent_mutation();

--
-- Name: signed_transaction_intents signed_transaction_intents_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER signed_transaction_intents_insert_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_signed_transaction_intent();

--
-- Name: solana_sweep_transaction_intents solana_sweep_transaction_intents_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER solana_sweep_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.solana_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_solana_sweep_transaction_intent_mutation();

--
-- Name: solana_sweep_transaction_intents solana_sweep_transaction_intents_validate; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER solana_sweep_transaction_intents_validate BEFORE INSERT ON public.solana_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_solana_sweep_transaction_intent();

--
-- Name: solana_transaction_intents solana_transaction_intents_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER solana_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.solana_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_solana_transaction_intent_mutation();

--
-- Name: solana_transaction_intents solana_transaction_intents_validate; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER solana_transaction_intents_validate BEFORE INSERT ON public.solana_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_solana_transaction_intent();

--
-- Name: bitcoin_utxo_reservations trg_bitcoin_reservation_release; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER trg_bitcoin_reservation_release AFTER UPDATE ON public.bitcoin_utxo_reservations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.assert_bitcoin_reservation_release();

--
-- Name: bitcoin_utxo_reservations trg_bitcoin_reservation_totals; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER trg_bitcoin_reservation_totals AFTER INSERT OR UPDATE ON public.bitcoin_utxo_reservations DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.assert_bitcoin_reservation_totals();

--
-- Name: bitcoin_utxo_reservations trg_bitcoin_reservations_lifecycle; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER trg_bitcoin_reservations_lifecycle BEFORE UPDATE ON public.bitcoin_utxo_reservations FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_reservation_lifecycle();

--
-- Name: bitcoin_utxos trg_bitcoin_utxos_lifecycle; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER trg_bitcoin_utxos_lifecycle BEFORE UPDATE ON public.bitcoin_utxos FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_utxo_lifecycle();

--
-- Name: bitcoin_utxos trg_bitcoin_utxos_reservation_network; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER trg_bitcoin_utxos_reservation_network BEFORE INSERT OR UPDATE ON public.bitcoin_utxos FOR EACH ROW EXECUTE FUNCTION public.assert_bitcoin_utxo_reservation_network();

--
-- Name: tron_sweep_transaction_intents tron_sweep_transaction_intents_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER tron_sweep_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.tron_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_tron_sweep_transaction_intent_mutation();

--
-- Name: tron_sweep_transaction_intents tron_sweep_transaction_intents_validate; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER tron_sweep_transaction_intents_validate BEFORE INSERT ON public.tron_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_tron_sweep_transaction_intent();

--
-- Name: tron_transaction_intents tron_transaction_intents_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER tron_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.tron_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_tron_transaction_intent_mutation();

--
-- Name: tron_transaction_intents tron_transaction_intents_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER tron_transaction_intents_insert_guard BEFORE INSERT ON public.tron_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_tron_transaction_intent();

--
-- Name: webhook_deliveries webhook_deliveries_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER webhook_deliveries_identity_guard BEFORE DELETE OR UPDATE ON public.webhook_deliveries FOR EACH ROW EXECUTE FUNCTION public.protect_webhook_delivery();

--
-- Name: webhook_deliveries webhook_deliveries_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER webhook_deliveries_insert_guard BEFORE INSERT ON public.webhook_deliveries FOR EACH ROW EXECUTE FUNCTION public.validate_new_webhook_delivery();

--
-- Name: webhook_endpoints webhook_endpoints_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER webhook_endpoints_identity_guard BEFORE DELETE OR UPDATE ON public.webhook_endpoints FOR EACH ROW EXECUTE FUNCTION public.protect_webhook_endpoint();

--
-- Name: webhook_endpoints webhook_endpoints_quota_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER webhook_endpoints_quota_guard BEFORE INSERT ON public.webhook_endpoints FOR EACH ROW EXECUTE FUNCTION public.enforce_webhook_endpoint_quota();

--
-- Name: withdrawal_reservations withdrawal_reservations_canonical_checkpoint_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER withdrawal_reservations_canonical_checkpoint_guard BEFORE INSERT ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation();

--
-- Name: withdrawal_reservations withdrawal_reservations_identity_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER withdrawal_reservations_identity_guard BEFORE DELETE OR UPDATE ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_reservation();

--
-- Name: withdrawal_reservations withdrawal_reservations_insert_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER withdrawal_reservations_insert_guard BEFORE INSERT ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.validate_new_withdrawal_reservation();

--
-- Name: withdrawals withdrawals_asset_amount_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER withdrawals_asset_amount_guard BEFORE INSERT ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_asset_and_amount();

--
-- Name: withdrawals withdrawals_confirmation_project_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER withdrawals_confirmation_project_guard AFTER INSERT OR UPDATE OF status, chain_transaction_id, tx_hash, blockchain_id, project_id ON public.withdrawals DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_confirmation_project_link();

--
-- Name: withdrawals withdrawals_identity_lifecycle_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER withdrawals_identity_lifecycle_guard BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_identity_and_lifecycle();

--
-- Name: withdrawals withdrawals_lease_fence_guard; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER withdrawals_lease_fence_guard BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_lease_fence();

--
-- Name: withdrawals withdrawals_lifecycle_outbox; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE CONSTRAINT TRIGGER withdrawals_lifecycle_outbox AFTER INSERT OR UPDATE ON public.withdrawals DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.append_withdrawal_lifecycle_event();

--
-- Name: xrpl_account_reserves xrpl_account_reserves_move_forward; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER xrpl_account_reserves_move_forward BEFORE DELETE OR UPDATE ON public.xrpl_account_reserves FOR EACH ROW EXECUTE FUNCTION public.protect_xrpl_account_reserve();

--
-- Name: xrpl_supported_issuers xrpl_supported_issuers_protected; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER xrpl_supported_issuers_protected BEFORE DELETE OR UPDATE ON public.xrpl_supported_issuers FOR EACH ROW EXECUTE FUNCTION public.protect_xrpl_supported_issuer();

--
-- Name: xrpl_sweep_account_reserves xrpl_sweep_account_reserves_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER xrpl_sweep_account_reserves_immutable BEFORE DELETE OR UPDATE ON public.xrpl_sweep_account_reserves FOR EACH ROW EXECUTE FUNCTION public.reject_xrpl_sweep_account_reserve_mutation();

--
-- Name: xrpl_sweep_account_reserves xrpl_sweep_account_reserves_validate; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER xrpl_sweep_account_reserves_validate BEFORE INSERT ON public.xrpl_sweep_account_reserves FOR EACH ROW EXECUTE FUNCTION public.validate_new_xrpl_sweep_account_reserve();

--
-- Name: xrpl_sweep_transaction_intents xrpl_sweep_transaction_intents_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER xrpl_sweep_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.xrpl_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_xrpl_sweep_transaction_intent_mutation();

--
-- Name: xrpl_sweep_transaction_intents xrpl_sweep_transaction_intents_validate; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER xrpl_sweep_transaction_intents_validate BEFORE INSERT ON public.xrpl_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_xrpl_sweep_transaction_intent();

--
-- Name: xrpl_transaction_intents xrpl_transaction_intents_immutable; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER xrpl_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.xrpl_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_xrpl_transaction_intent_mutation();

--
-- Name: xrpl_transaction_intents xrpl_transaction_intents_validate; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER xrpl_transaction_intents_validate BEFORE INSERT ON public.xrpl_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_xrpl_transaction_intent();

--
-- Name: xrpl_trust_lines xrpl_trust_lines_protected; Type: TRIGGER; Schema: public; Owner: fiatless_schema_owner
--

CREATE TRIGGER xrpl_trust_lines_protected BEFORE INSERT OR DELETE OR UPDATE ON public.xrpl_trust_lines FOR EACH ROW EXECUTE FUNCTION public.protect_xrpl_trust_line();

--
-- Name: api_keys api_keys_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.api_keys
    ADD CONSTRAINT api_keys_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: asset_allowlist_revisions asset_allowlist_revisions_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.asset_allowlist_revisions
    ADD CONSTRAINT asset_allowlist_revisions_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: audit_events audit_events_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.audit_events
    ADD CONSTRAINT audit_events_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_broadcast_attempts bitcoin_sweep_broadcast_attempts_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_broadcast_attempts
    ADD CONSTRAINT bitcoin_sweep_broadcast_attempts_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_broadcast_attempts bitcoin_sweep_broadcast_attempts_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_broadcast_attempts
    ADD CONSTRAINT bitcoin_sweep_broadcast_attempts_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.bitcoin_sweep_runs(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_broadcast_attempts bitcoin_sweep_broadcast_attempts_sweep_intent_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_broadcast_attempts
    ADD CONSTRAINT bitcoin_sweep_broadcast_attempts_sweep_intent_id_fkey FOREIGN KEY (sweep_intent_id) REFERENCES public.bitcoin_sweep_intents(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_intents bitcoin_sweep_intents_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_intents
    ADD CONSTRAINT bitcoin_sweep_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_intents bitcoin_sweep_intents_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_intents
    ADD CONSTRAINT bitcoin_sweep_intents_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_intents bitcoin_sweep_intents_reservation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_intents
    ADD CONSTRAINT bitcoin_sweep_intents_reservation_id_fkey FOREIGN KEY (reservation_id) REFERENCES public.bitcoin_utxo_reservations(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_intents bitcoin_sweep_intents_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_intents
    ADD CONSTRAINT bitcoin_sweep_intents_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.bitcoin_sweep_runs(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_runs bitcoin_sweep_runs_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_runs
    ADD CONSTRAINT bitcoin_sweep_runs_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_runs bitcoin_sweep_runs_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_runs
    ADD CONSTRAINT bitcoin_sweep_runs_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_runs bitcoin_sweep_runs_reservation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_runs
    ADD CONSTRAINT bitcoin_sweep_runs_reservation_id_fkey FOREIGN KEY (reservation_id) REFERENCES public.bitcoin_utxo_reservations(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_transaction_links bitcoin_sweep_transaction_links_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_transaction_links
    ADD CONSTRAINT bitcoin_sweep_transaction_links_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_transaction_links bitcoin_sweep_transaction_links_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_transaction_links
    ADD CONSTRAINT bitcoin_sweep_transaction_links_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_transaction_links bitcoin_sweep_transaction_links_run_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_transaction_links
    ADD CONSTRAINT bitcoin_sweep_transaction_links_run_id_fkey FOREIGN KEY (run_id) REFERENCES public.bitcoin_sweep_runs(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_transaction_links bitcoin_sweep_transaction_links_sweep_intent_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_transaction_links
    ADD CONSTRAINT bitcoin_sweep_transaction_links_sweep_intent_id_fkey FOREIGN KEY (sweep_intent_id) REFERENCES public.bitcoin_sweep_intents(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_transaction_intents bitcoin_transaction_intents_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_transaction_intents
    ADD CONSTRAINT bitcoin_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_transaction_intents bitcoin_transaction_intents_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_transaction_intents
    ADD CONSTRAINT bitcoin_transaction_intents_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_transaction_intents bitcoin_transaction_intents_reservation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_transaction_intents
    ADD CONSTRAINT bitcoin_transaction_intents_reservation_id_fkey FOREIGN KEY (reservation_id) REFERENCES public.bitcoin_utxo_reservations(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_utxo_ingestion_cursors bitcoin_utxo_ingestion_cursors_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_utxo_ingestion_cursors
    ADD CONSTRAINT bitcoin_utxo_ingestion_cursors_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: bitcoin_utxo_reservations bitcoin_utxo_reservations_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_utxo_reservations
    ADD CONSTRAINT bitcoin_utxo_reservations_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id);

--
-- Name: bitcoin_utxo_reservations bitcoin_utxo_reservations_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_utxo_reservations
    ADD CONSTRAINT bitcoin_utxo_reservations_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id);

--
-- Name: bitcoin_utxo_reservations bitcoin_utxo_reservations_withdrawal_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_utxo_reservations
    ADD CONSTRAINT bitcoin_utxo_reservations_withdrawal_id_fkey FOREIGN KEY (withdrawal_id) REFERENCES public.withdrawals(id);

--
-- Name: bitcoin_utxos bitcoin_utxos_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_utxos
    ADD CONSTRAINT bitcoin_utxos_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id);

--
-- Name: bitcoin_utxos bitcoin_utxos_chain_transaction_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_utxos
    ADD CONSTRAINT bitcoin_utxos_chain_transaction_id_fkey FOREIGN KEY (chain_transaction_id) REFERENCES public.chain_transactions(id);

--
-- Name: bitcoin_utxos bitcoin_utxos_observed_block_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_utxos
    ADD CONSTRAINT bitcoin_utxos_observed_block_id_fkey FOREIGN KEY (observed_block_id) REFERENCES public.chain_blocks(id);

--
-- Name: bitcoin_utxos bitcoin_utxos_reserved_by_reservation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_utxos
    ADD CONSTRAINT bitcoin_utxos_reserved_by_reservation_id_fkey FOREIGN KEY (reserved_by_reservation_id) REFERENCES public.bitcoin_utxo_reservations(id);

--
-- Name: bitcoin_utxos bitcoin_utxos_spent_by_reservation_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_utxos
    ADD CONSTRAINT bitcoin_utxos_spent_by_reservation_id_fkey FOREIGN KEY (spent_by_reservation_id) REFERENCES public.bitcoin_utxo_reservations(id) ON DELETE RESTRICT;

--
-- Name: blockchain_parses blockchain_parses_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.blockchain_parses
    ADD CONSTRAINT blockchain_parses_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id);

--
-- Name: blockchains blockchains_chain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.blockchains
    ADD CONSTRAINT blockchains_chain_id_fkey FOREIGN KEY (chain_id) REFERENCES public.chains(id);

--
-- Name: chain_assets chain_assets_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_assets
    ADD CONSTRAINT chain_assets_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: chain_blocks chain_blocks_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_blocks
    ADD CONSTRAINT chain_blocks_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: chain_effects chain_effects_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_effects
    ADD CONSTRAINT chain_effects_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: chain_effects chain_effects_wallet_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_effects
    ADD CONSTRAINT chain_effects_wallet_id_fkey FOREIGN KEY (wallet_id) REFERENCES public.wallets(id) ON DELETE SET NULL;

--
-- Name: chain_event_observations chain_event_observations_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_event_observations
    ADD CONSTRAINT chain_event_observations_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: chain_events chain_events_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_events
    ADD CONSTRAINT chain_events_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: chain_ingest_conflicts chain_ingest_conflicts_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_ingest_conflicts
    ADD CONSTRAINT chain_ingest_conflicts_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: chain_runtime_identities chain_runtime_identities_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_runtime_identities
    ADD CONSTRAINT chain_runtime_identities_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: chain_signer_bindings chain_signer_bindings_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_signer_bindings
    ADD CONSTRAINT chain_signer_bindings_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: chain_sync_checkpoints chain_sync_checkpoints_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_sync_checkpoints
    ADD CONSTRAINT chain_sync_checkpoints_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: chain_transactions chain_transactions_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_transactions
    ADD CONSTRAINT chain_transactions_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: chains chains_native_coin_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chains
    ADD CONSTRAINT chains_native_coin_id_fkey FOREIGN KEY (native_coin_id) REFERENCES public.coins(id);

--
-- Name: confirmation_policies confirmation_policies_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.confirmation_policies
    ADD CONSTRAINT confirmation_policies_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: confirmation_policy_heads confirmation_policy_heads_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.confirmation_policy_heads
    ADD CONSTRAINT confirmation_policy_heads_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: deposit_wallets deposit_wallets_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallets
    ADD CONSTRAINT deposit_wallets_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: deposit_wallets deposit_wallets_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallets
    ADD CONSTRAINT deposit_wallets_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: deposit_wallets deposit_wallets_wallet_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallets
    ADD CONSTRAINT deposit_wallets_wallet_id_fkey FOREIGN KEY (wallet_id) REFERENCES public.wallets(id) ON DELETE RESTRICT;

--
-- Name: evm_account_nonce_states evm_account_nonce_states_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_account_nonce_states
    ADD CONSTRAINT evm_account_nonce_states_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_canonical_reorg_cases evm_sweep_canonical_reorg_cases_audit_event_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_audit_event_id_fkey FOREIGN KEY (audit_event_id) REFERENCES public.audit_events(id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_canonical_reorg_cases evm_sweep_canonical_reorg_cases_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_canonical_reorg_cases evm_sweep_canonical_reorg_cases_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_reconciliation_cases evm_sweep_reconciliation_cases_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT evm_sweep_reconciliation_cases_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: audit_events fk_audit_events_api_key_project; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.audit_events
    ADD CONSTRAINT fk_audit_events_api_key_project FOREIGN KEY (api_key_id, project_id) REFERENCES public.api_keys(id, project_id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_runs fk_bitcoin_sweep_runs_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_runs
    ADD CONSTRAINT fk_bitcoin_sweep_runs_asset FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: bitcoin_sweep_transaction_links fk_bitcoin_sweep_transaction_links_transaction; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_sweep_transaction_links
    ADD CONSTRAINT fk_bitcoin_sweep_transaction_links_transaction FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: bitcoin_transaction_intents fk_bitcoin_transaction_intents_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.bitcoin_transaction_intents
    ADD CONSTRAINT fk_bitcoin_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id) REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: chain_asset_states fk_chain_asset_states_allowlist; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_asset_states
    ADD CONSTRAINT fk_chain_asset_states_allowlist FOREIGN KEY (blockchain_id, allowlist_revision) REFERENCES public.asset_allowlist_revisions(blockchain_id, revision) ON DELETE RESTRICT;

--
-- Name: chain_asset_states fk_chain_asset_states_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_asset_states
    ADD CONSTRAINT fk_chain_asset_states_asset FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: chain_assets fk_chain_assets_coin; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_assets
    ADD CONSTRAINT fk_chain_assets_coin FOREIGN KEY (coin_id) REFERENCES public.coins(id) ON DELETE RESTRICT;

--
-- Name: chain_assets fk_chain_assets_legacy_token; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_assets
    ADD CONSTRAINT fk_chain_assets_legacy_token FOREIGN KEY (legacy_token_id, blockchain_id) REFERENCES public.tokens(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: chain_assets fk_chain_assets_registered_revision; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_assets
    ADD CONSTRAINT fk_chain_assets_registered_revision FOREIGN KEY (blockchain_id, registered_revision) REFERENCES public.asset_allowlist_revisions(blockchain_id, revision) ON DELETE RESTRICT;

--
-- Name: chain_effects fk_chain_effects_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_effects
    ADD CONSTRAINT fk_chain_effects_asset FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: chain_effects fk_chain_effects_event; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_effects
    ADD CONSTRAINT fk_chain_effects_event FOREIGN KEY (event_id, blockchain_id) REFERENCES public.chain_events(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: chain_event_observations fk_chain_event_observations_event; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_event_observations
    ADD CONSTRAINT fk_chain_event_observations_event FOREIGN KEY (chain_event_id, blockchain_id) REFERENCES public.chain_events(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: chain_events fk_chain_events_allowlist; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_events
    ADD CONSTRAINT fk_chain_events_allowlist FOREIGN KEY (blockchain_id, allowlist_revision) REFERENCES public.asset_allowlist_revisions(blockchain_id, revision) ON DELETE RESTRICT;

--
-- Name: chain_events fk_chain_events_block; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_events
    ADD CONSTRAINT fk_chain_events_block FOREIGN KEY (block_id, blockchain_id) REFERENCES public.chain_blocks(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: chain_events fk_chain_events_chain_transaction; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_events
    ADD CONSTRAINT fk_chain_events_chain_transaction FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: chain_sync_checkpoints fk_chain_sync_checkpoints_allowlist; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_sync_checkpoints
    ADD CONSTRAINT fk_chain_sync_checkpoints_allowlist FOREIGN KEY (blockchain_id, allowlist_revision) REFERENCES public.asset_allowlist_revisions(blockchain_id, revision) ON DELETE RESTRICT;

--
-- Name: chain_sync_checkpoints fk_chain_sync_checkpoints_block; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_sync_checkpoints
    ADD CONSTRAINT fk_chain_sync_checkpoints_block FOREIGN KEY (last_block_id, blockchain_id) REFERENCES public.chain_blocks(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: chain_transactions fk_chain_transactions_inclusion_block; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_transactions
    ADD CONSTRAINT fk_chain_transactions_inclusion_block FOREIGN KEY (inclusion_block_id, blockchain_id) REFERENCES public.chain_blocks(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: chain_transactions fk_chain_transactions_policy; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.chain_transactions
    ADD CONSTRAINT fk_chain_transactions_policy FOREIGN KEY (effective_policy_id, effective_policy_version, blockchain_id) REFERENCES public.confirmation_policies(id, version, blockchain_id) ON DELETE RESTRICT;

--
-- Name: confirmation_policy_heads fk_confirmation_policy_heads_policy; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.confirmation_policy_heads
    ADD CONSTRAINT fk_confirmation_policy_heads_policy FOREIGN KEY (policy_id, policy_version, blockchain_id) REFERENCES public.confirmation_policies(id, version, blockchain_id) ON DELETE RESTRICT;

--
-- Name: deposit_wallet_requested_assets fk_deposit_requested_assets_allowlist; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallet_requested_assets
    ADD CONSTRAINT fk_deposit_requested_assets_allowlist FOREIGN KEY (blockchain_id, allowlist_revision) REFERENCES public.asset_allowlist_revisions(blockchain_id, revision) ON DELETE RESTRICT;

--
-- Name: deposit_wallet_requested_assets fk_deposit_requested_assets_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallet_requested_assets
    ADD CONSTRAINT fk_deposit_requested_assets_asset FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: deposit_wallet_requested_assets fk_deposit_requested_assets_wallet; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.deposit_wallet_requested_assets
    ADD CONSTRAINT fk_deposit_requested_assets_wallet FOREIGN KEY (deposit_wallet_id, blockchain_id) REFERENCES public.deposit_wallets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_nonce_allocations fk_evm_nonce_allocations_state; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_nonce_allocations
    ADD CONSTRAINT fk_evm_nonce_allocations_state FOREIGN KEY (nonce_state_id, blockchain_id, address) REFERENCES public.evm_account_nonce_states(id, blockchain_id, address) ON DELETE RESTRICT;

--
-- Name: evm_nonce_allocations fk_evm_nonce_allocations_withdrawal; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_nonce_allocations
    ADD CONSTRAINT fk_evm_nonce_allocations_withdrawal FOREIGN KEY (withdrawal_id, blockchain_id) REFERENCES public.withdrawals(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_balance_observations fk_evm_sweep_balance_observations_block; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT fk_evm_sweep_balance_observations_block FOREIGN KEY (block_id, blockchain_id) REFERENCES public.chain_blocks(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_balance_observations fk_evm_sweep_balance_observations_checkpoint; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT fk_evm_sweep_balance_observations_checkpoint FOREIGN KEY (checkpoint_id, blockchain_id) REFERENCES public.chain_sync_checkpoints(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_balance_observations fk_evm_sweep_balance_observations_item; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT fk_evm_sweep_balance_observations_item FOREIGN KEY (evm_sweep_item_id, blockchain_id) REFERENCES public.evm_sweep_items(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_balance_observations fk_evm_sweep_balance_observations_policy; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_balance_observations
    ADD CONSTRAINT fk_evm_sweep_balance_observations_policy FOREIGN KEY (confirmation_policy_id, confirmation_policy_version, blockchain_id) REFERENCES public.confirmation_policies(id, version, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_broadcast_attempts fk_evm_sweep_broadcast_attempts_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT fk_evm_sweep_broadcast_attempts_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_broadcast_attempts fk_evm_sweep_broadcast_attempts_reconciliation; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_broadcast_attempts
    ADD CONSTRAINT fk_evm_sweep_broadcast_attempts_reconciliation FOREIGN KEY (reconciliation_case_id, signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_reconciliation_cases(id, signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_canonical_reorg_account_fences fk_evm_sweep_canonical_reorg_account_fence_account; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_account_fences
    ADD CONSTRAINT fk_evm_sweep_canonical_reorg_account_fence_account FOREIGN KEY (project_asset_account_id, project_id, blockchain_id, chain_asset_id) REFERENCES public.project_asset_accounts(id, project_id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_canonical_reorg_account_fences fk_evm_sweep_canonical_reorg_account_fence_case; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_account_fences
    ADD CONSTRAINT fk_evm_sweep_canonical_reorg_account_fence_case FOREIGN KEY (case_id, project_id, blockchain_id) REFERENCES public.evm_sweep_canonical_reorg_cases(id, project_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_canonical_reorg_cases fk_evm_sweep_canonical_reorg_case_execution; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT fk_evm_sweep_canonical_reorg_case_execution FOREIGN KEY (evm_sweep_leg_execution_id, project_id, blockchain_id) REFERENCES public.evm_sweep_leg_executions(id, project_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_canonical_reorg_cases fk_evm_sweep_canonical_reorg_case_former_block; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT fk_evm_sweep_canonical_reorg_case_former_block FOREIGN KEY (former_inclusion_block_id, blockchain_id) REFERENCES public.chain_blocks(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_canonical_reorg_cases fk_evm_sweep_canonical_reorg_case_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT fk_evm_sweep_canonical_reorg_case_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_canonical_reorg_cases fk_evm_sweep_canonical_reorg_case_transaction; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT fk_evm_sweep_canonical_reorg_case_transaction FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_erc20_balance_observations fk_evm_sweep_erc20_observations_block; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT fk_evm_sweep_erc20_observations_block FOREIGN KEY (block_id, blockchain_id) REFERENCES public.chain_blocks(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_erc20_balance_observations fk_evm_sweep_erc20_observations_checkpoint; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT fk_evm_sweep_erc20_observations_checkpoint FOREIGN KEY (checkpoint_id, blockchain_id) REFERENCES public.chain_sync_checkpoints(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_erc20_balance_observations fk_evm_sweep_erc20_observations_item; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT fk_evm_sweep_erc20_observations_item FOREIGN KEY (evm_sweep_item_id, blockchain_id, token_chain_asset_id) REFERENCES public.evm_sweep_items(id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_erc20_balance_observations fk_evm_sweep_erc20_observations_native_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT fk_evm_sweep_erc20_observations_native_asset FOREIGN KEY (native_chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_erc20_balance_observations fk_evm_sweep_erc20_observations_policy; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT fk_evm_sweep_erc20_observations_policy FOREIGN KEY (confirmation_policy_id, confirmation_policy_version, blockchain_id) REFERENCES public.confirmation_policies(id, version, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_erc20_balance_observations fk_evm_sweep_erc20_observations_token_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_balance_observations
    ADD CONSTRAINT fk_evm_sweep_erc20_observations_token_asset FOREIGN KEY (token_chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_erc20_plan_legs fk_evm_sweep_erc20_plan_legs_dependency; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT fk_evm_sweep_erc20_plan_legs_dependency FOREIGN KEY (depends_on_leg_id, erc20_plan_id) REFERENCES public.evm_sweep_erc20_plan_legs(id, erc20_plan_id) ON DELETE RESTRICT DEFERRABLE;

--
-- Name: evm_sweep_erc20_plan_legs fk_evm_sweep_erc20_plan_legs_plan; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT fk_evm_sweep_erc20_plan_legs_plan FOREIGN KEY (erc20_plan_id, blockchain_id) REFERENCES public.evm_sweep_erc20_plans(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_erc20_plans fk_evm_sweep_erc20_plans_item; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT fk_evm_sweep_erc20_plans_item FOREIGN KEY (evm_sweep_item_id, blockchain_id, token_chain_asset_id) REFERENCES public.evm_sweep_items(id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_erc20_plans fk_evm_sweep_erc20_plans_native_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT fk_evm_sweep_erc20_plans_native_asset FOREIGN KEY (native_chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_erc20_plans fk_evm_sweep_erc20_plans_observation; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT fk_evm_sweep_erc20_plans_observation FOREIGN KEY (erc20_balance_observation_id, evm_sweep_item_id, blockchain_id) REFERENCES public.evm_sweep_erc20_balance_observations(id, evm_sweep_item_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_erc20_plans fk_evm_sweep_erc20_plans_token_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_erc20_plans
    ADD CONSTRAINT fk_evm_sweep_erc20_plans_token_asset FOREIGN KEY (token_chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_fee_reservations fk_evm_sweep_fee_reservations_account; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_account FOREIGN KEY (project_asset_account_id, project_id, blockchain_id, native_chain_asset_id) REFERENCES public.project_asset_accounts(id, project_id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_fee_reservations fk_evm_sweep_fee_reservations_erc20_plan; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_erc20_plan FOREIGN KEY (erc20_plan_id) REFERENCES public.evm_sweep_erc20_plans(id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_fee_reservations fk_evm_sweep_fee_reservations_item; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_item FOREIGN KEY (evm_sweep_item_id, project_id, blockchain_id) REFERENCES public.evm_sweep_items(id, project_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_fee_reservations fk_evm_sweep_fee_reservations_native_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_native_asset FOREIGN KEY (native_chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_fee_reservations fk_evm_sweep_fee_reservations_native_plan; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_native_plan FOREIGN KEY (native_plan_id) REFERENCES public.evm_sweep_native_plans(id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_fee_reservations fk_evm_sweep_fee_reservations_settlement; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_reservations
    ADD CONSTRAINT fk_evm_sweep_fee_reservations_settlement FOREIGN KEY (settlement_posting_id) REFERENCES public.project_asset_postings(id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_fee_settlements fk_evm_sweep_fee_settlements_execution; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_settlements
    ADD CONSTRAINT fk_evm_sweep_fee_settlements_execution FOREIGN KEY (evm_sweep_leg_execution_id, project_id, blockchain_id) REFERENCES public.evm_sweep_leg_executions(id, project_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_fee_settlements fk_evm_sweep_fee_settlements_posting; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_settlements
    ADD CONSTRAINT fk_evm_sweep_fee_settlements_posting FOREIGN KEY (project_asset_posting_id) REFERENCES public.project_asset_postings(id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_fee_settlements fk_evm_sweep_fee_settlements_reservation; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_fee_settlements
    ADD CONSTRAINT fk_evm_sweep_fee_settlements_reservation FOREIGN KEY (fee_reservation_id) REFERENCES public.evm_sweep_fee_reservations(id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_items fk_evm_sweep_items_session; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT fk_evm_sweep_items_session FOREIGN KEY (session_id, project_id, blockchain_id, chain_asset_id) REFERENCES public.evm_sweep_sessions(id, project_id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_items fk_evm_sweep_items_wallet; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_items
    ADD CONSTRAINT fk_evm_sweep_items_wallet FOREIGN KEY (deposit_wallet_id, project_id, blockchain_id) REFERENCES public.deposit_wallets(id, project_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_leg_executions fk_evm_sweep_leg_executions_erc20_leg; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT fk_evm_sweep_leg_executions_erc20_leg FOREIGN KEY (erc20_plan_leg_id, erc20_plan_id, blockchain_id, leg_ordinal, kind, source_address) REFERENCES public.evm_sweep_erc20_plan_legs(id, erc20_plan_id, blockchain_id, ordinal, kind, from_address) ON DELETE RESTRICT;

--
-- Name: evm_sweep_leg_executions fk_evm_sweep_leg_executions_erc20_plan; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT fk_evm_sweep_leg_executions_erc20_plan FOREIGN KEY (erc20_plan_id, evm_sweep_item_id, blockchain_id, chain_asset_id, plan_generation) REFERENCES public.evm_sweep_erc20_plans(id, evm_sweep_item_id, blockchain_id, token_chain_asset_id, plan_generation) ON DELETE RESTRICT;

--
-- Name: evm_sweep_leg_executions fk_evm_sweep_leg_executions_fee; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT fk_evm_sweep_leg_executions_fee FOREIGN KEY (fee_reservation_id, evm_sweep_item_id, project_id, blockchain_id) REFERENCES public.evm_sweep_fee_reservations(id, evm_sweep_item_id, project_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_leg_executions fk_evm_sweep_leg_executions_item; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT fk_evm_sweep_leg_executions_item FOREIGN KEY (evm_sweep_item_id, session_id, project_id, blockchain_id, chain_asset_id) REFERENCES public.evm_sweep_items(id, session_id, project_id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_leg_executions fk_evm_sweep_leg_executions_native_plan; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_leg_executions
    ADD CONSTRAINT fk_evm_sweep_leg_executions_native_plan FOREIGN KEY (native_plan_id, evm_sweep_item_id, blockchain_id, chain_asset_id, plan_generation, source_address, destination_address) REFERENCES public.evm_sweep_native_plans(id, evm_sweep_item_id, blockchain_id, chain_asset_id, plan_generation, source_address, destination_address) ON DELETE RESTRICT;

--
-- Name: evm_sweep_native_plans fk_evm_sweep_native_plans_item; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_native_plans
    ADD CONSTRAINT fk_evm_sweep_native_plans_item FOREIGN KEY (evm_sweep_item_id, blockchain_id, chain_asset_id) REFERENCES public.evm_sweep_items(id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_native_plans fk_evm_sweep_native_plans_observation; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_native_plans
    ADD CONSTRAINT fk_evm_sweep_native_plans_observation FOREIGN KEY (balance_observation_id, evm_sweep_item_id, blockchain_id) REFERENCES public.evm_sweep_balance_observations(id, evm_sweep_item_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_nonce_allocations fk_evm_sweep_nonce_allocations_execution; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT fk_evm_sweep_nonce_allocations_execution FOREIGN KEY (evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_leg_executions(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_nonce_allocations fk_evm_sweep_nonce_allocations_state; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_nonce_allocations
    ADD CONSTRAINT fk_evm_sweep_nonce_allocations_state FOREIGN KEY (nonce_state_id, blockchain_id, address) REFERENCES public.evm_account_nonce_states(id, blockchain_id, address) ON DELETE RESTRICT;

--
-- Name: evm_sweep_reconciliation_cases fk_evm_sweep_reconciliation_attempt; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT fk_evm_sweep_reconciliation_attempt FOREIGN KEY (broadcast_attempt_id, signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_broadcast_attempts(id, signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_reconciliation_cases fk_evm_sweep_reconciliation_execution; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT fk_evm_sweep_reconciliation_execution FOREIGN KEY (evm_sweep_leg_execution_id, project_id, blockchain_id) REFERENCES public.evm_sweep_leg_executions(id, project_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_reconciliation_cases fk_evm_sweep_reconciliation_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT fk_evm_sweep_reconciliation_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_sessions fk_evm_sweep_sessions_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_sessions
    ADD CONSTRAINT fk_evm_sweep_sessions_asset FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_sessions fk_evm_sweep_sessions_project; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_sessions
    ADD CONSTRAINT fk_evm_sweep_sessions_project FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_signed_transaction_intents fk_evm_sweep_signed_intents_allocation; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT fk_evm_sweep_signed_intents_allocation FOREIGN KEY (evm_sweep_nonce_allocation_id, evm_sweep_leg_execution_id, blockchain_id, signing_generation) REFERENCES public.evm_sweep_nonce_allocations(id, evm_sweep_leg_execution_id, blockchain_id, generation) ON DELETE RESTRICT;

--
-- Name: evm_sweep_signed_transaction_intents fk_evm_sweep_signed_intents_execution; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_signed_transaction_intents
    ADD CONSTRAINT fk_evm_sweep_signed_intents_execution FOREIGN KEY (evm_sweep_leg_execution_id, evm_sweep_item_id, blockchain_id) REFERENCES public.evm_sweep_leg_executions(id, evm_sweep_item_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_transaction_links fk_evm_sweep_transaction_links_execution; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT fk_evm_sweep_transaction_links_execution FOREIGN KEY (evm_sweep_leg_execution_id, project_id, blockchain_id) REFERENCES public.evm_sweep_leg_executions(id, project_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_transaction_links fk_evm_sweep_transaction_links_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT fk_evm_sweep_transaction_links_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: evm_sweep_transaction_links fk_evm_sweep_transaction_links_transaction; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.evm_sweep_transaction_links
    ADD CONSTRAINT fk_evm_sweep_transaction_links_transaction FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: history_backfill_jobs fk_history_backfill_jobs_allowlist; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.history_backfill_jobs
    ADD CONSTRAINT fk_history_backfill_jobs_allowlist FOREIGN KEY (blockchain_id, allowlist_revision) REFERENCES public.asset_allowlist_revisions(blockchain_id, revision) ON DELETE RESTRICT;

--
-- Name: history_backfill_jobs fk_history_backfill_jobs_deposit_wallet; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.history_backfill_jobs
    ADD CONSTRAINT fk_history_backfill_jobs_deposit_wallet FOREIGN KEY (deposit_wallet_id, project_id, blockchain_id) REFERENCES public.deposit_wallets(id, project_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: history_backfill_job_assets fk_history_job_assets_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.history_backfill_job_assets
    ADD CONSTRAINT fk_history_job_assets_asset FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: history_backfill_job_assets fk_history_job_assets_job; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.history_backfill_job_assets
    ADD CONSTRAINT fk_history_job_assets_job FOREIGN KEY (history_backfill_job_id, deposit_wallet_id, blockchain_id) REFERENCES public.history_backfill_jobs(id, deposit_wallet_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: history_backfill_job_assets fk_history_job_assets_requested_snapshot; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.history_backfill_job_assets
    ADD CONSTRAINT fk_history_job_assets_requested_snapshot FOREIGN KEY (deposit_wallet_id, chain_asset_id, blockchain_id, allowlist_revision) REFERENCES public.deposit_wallet_requested_assets(deposit_wallet_id, chain_asset_id, blockchain_id, allowlist_revision) ON DELETE RESTRICT;

--
-- Name: idempotency_keys fk_idempotency_keys_api_key_project; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.idempotency_keys
    ADD CONSTRAINT fk_idempotency_keys_api_key_project FOREIGN KEY (api_key_id, project_id) REFERENCES public.api_keys(id, project_id) ON DELETE RESTRICT;

--
-- Name: outbound_broadcast_attempts fk_outbound_broadcast_attempts_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_broadcast_attempts
    ADD CONSTRAINT fk_outbound_broadcast_attempts_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id) REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: outbound_broadcast_attempts fk_outbound_broadcast_attempts_reconciliation; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_broadcast_attempts
    ADD CONSTRAINT fk_outbound_broadcast_attempts_reconciliation FOREIGN KEY (reconciliation_case_id, signed_transaction_intent_id, withdrawal_id, blockchain_id) REFERENCES public.outbound_reconciliation_cases(id, signed_transaction_intent_id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: outbound_canonical_reorg_account_fences fk_outbound_canonical_reorg_account_fence_account; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_account_fences
    ADD CONSTRAINT fk_outbound_canonical_reorg_account_fence_account FOREIGN KEY (project_asset_account_id, project_id, blockchain_id, chain_asset_id) REFERENCES public.project_asset_accounts(id, project_id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: outbound_canonical_reorg_account_fences fk_outbound_canonical_reorg_account_fence_case; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_account_fences
    ADD CONSTRAINT fk_outbound_canonical_reorg_account_fence_case FOREIGN KEY (case_id, project_id, blockchain_id) REFERENCES public.outbound_canonical_reorg_cases(id, project_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: outbound_canonical_reorg_cases fk_outbound_canonical_reorg_case_former_block; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT fk_outbound_canonical_reorg_case_former_block FOREIGN KEY (former_inclusion_block_id, blockchain_id) REFERENCES public.chain_blocks(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: outbound_canonical_reorg_cases fk_outbound_canonical_reorg_case_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT fk_outbound_canonical_reorg_case_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id) REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: outbound_canonical_reorg_cases fk_outbound_canonical_reorg_case_nonce; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT fk_outbound_canonical_reorg_case_nonce FOREIGN KEY (evm_nonce_allocation_id, withdrawal_id, blockchain_id) REFERENCES public.evm_nonce_allocations(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: outbound_canonical_reorg_cases fk_outbound_canonical_reorg_case_transaction; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT fk_outbound_canonical_reorg_case_transaction FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: outbound_canonical_reorg_cases fk_outbound_canonical_reorg_case_withdrawal; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT fk_outbound_canonical_reorg_case_withdrawal FOREIGN KEY (withdrawal_id, project_id, blockchain_id, chain_asset_id) REFERENCES public.withdrawals(id, project_id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: outbound_reconciliation_cases fk_outbound_reconciliation_attempt; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_reconciliation_cases
    ADD CONSTRAINT fk_outbound_reconciliation_attempt FOREIGN KEY (broadcast_attempt_id, signed_transaction_intent_id) REFERENCES public.outbound_broadcast_attempts(id, signed_transaction_intent_id) ON DELETE RESTRICT;

--
-- Name: outbound_reconciliation_cases fk_outbound_reconciliation_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_reconciliation_cases
    ADD CONSTRAINT fk_outbound_reconciliation_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id) REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: project_asset_accounts fk_project_asset_accounts_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_accounts
    ADD CONSTRAINT fk_project_asset_accounts_asset FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: project_asset_postings fk_project_asset_postings_account; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_postings
    ADD CONSTRAINT fk_project_asset_postings_account FOREIGN KEY (project_asset_account_id, project_id, blockchain_id, chain_asset_id) REFERENCES public.project_asset_accounts(id, project_id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: project_asset_postings fk_project_asset_postings_effect; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_postings
    ADD CONSTRAINT fk_project_asset_postings_effect FOREIGN KEY (chain_effect_id, blockchain_id, chain_asset_id) REFERENCES public.chain_effects(id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: project_asset_postings fk_project_asset_postings_withdrawal; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_postings
    ADD CONSTRAINT fk_project_asset_postings_withdrawal FOREIGN KEY (withdrawal_id, project_id, blockchain_id) REFERENCES public.withdrawals(id, project_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: project_chain_transaction_roles fk_project_chain_transaction_roles_transaction; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_chain_transaction_roles
    ADD CONSTRAINT fk_project_chain_transaction_roles_transaction FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: project_chain_transactions fk_project_chain_transactions_transaction; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_chain_transactions
    ADD CONSTRAINT fk_project_chain_transactions_transaction FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: signed_transaction_intents fk_signed_transaction_intents_evm_nonce; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.signed_transaction_intents
    ADD CONSTRAINT fk_signed_transaction_intents_evm_nonce FOREIGN KEY (evm_nonce_allocation_id, withdrawal_id, blockchain_id) REFERENCES public.evm_nonce_allocations(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: signed_transaction_intents fk_signed_transaction_intents_withdrawal; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.signed_transaction_intents
    ADD CONSTRAINT fk_signed_transaction_intents_withdrawal FOREIGN KEY (withdrawal_id, project_id, blockchain_id, chain_asset_id) REFERENCES public.withdrawals(id, project_id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: solana_sweep_transaction_intents fk_solana_sweep_transaction_intents_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.solana_sweep_transaction_intents
    ADD CONSTRAINT fk_solana_sweep_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: solana_transaction_intents fk_solana_transaction_intents_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.solana_transaction_intents
    ADD CONSTRAINT fk_solana_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id) REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: tron_sweep_transaction_intents fk_tron_sweep_transaction_intents_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.tron_sweep_transaction_intents
    ADD CONSTRAINT fk_tron_sweep_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: tron_transaction_intents fk_tron_transaction_intents_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.tron_transaction_intents
    ADD CONSTRAINT fk_tron_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id) REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: webhook_deliveries fk_webhook_deliveries_endpoint; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.webhook_deliveries
    ADD CONSTRAINT fk_webhook_deliveries_endpoint FOREIGN KEY (webhook_endpoint_id, project_id) REFERENCES public.webhook_endpoints(id, project_id) ON DELETE RESTRICT;

--
-- Name: withdrawal_reservations fk_withdrawal_reservations_account; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawal_reservations
    ADD CONSTRAINT fk_withdrawal_reservations_account FOREIGN KEY (project_asset_account_id, project_id, blockchain_id, chain_asset_id) REFERENCES public.project_asset_accounts(id, project_id, blockchain_id, chain_asset_id) ON DELETE RESTRICT;

--
-- Name: withdrawal_reservations fk_withdrawal_reservations_withdrawal; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawal_reservations
    ADD CONSTRAINT fk_withdrawal_reservations_withdrawal FOREIGN KEY (withdrawal_id, project_id, blockchain_id) REFERENCES public.withdrawals(id, project_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: withdrawals fk_withdrawals_allowlist; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawals
    ADD CONSTRAINT fk_withdrawals_allowlist FOREIGN KEY (blockchain_id, allowlist_revision) REFERENCES public.asset_allowlist_revisions(blockchain_id, revision) ON DELETE RESTRICT;

--
-- Name: withdrawals fk_withdrawals_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawals
    ADD CONSTRAINT fk_withdrawals_asset FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: withdrawals fk_withdrawals_chain_transaction; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawals
    ADD CONSTRAINT fk_withdrawals_chain_transaction FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: xrpl_sweep_account_reserves fk_xrpl_sweep_account_reserves_observation; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_sweep_account_reserves
    ADD CONSTRAINT fk_xrpl_sweep_account_reserves_observation FOREIGN KEY (balance_observation_id, evm_sweep_item_id, blockchain_id) REFERENCES public.evm_sweep_balance_observations(id, evm_sweep_item_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: xrpl_sweep_transaction_intents fk_xrpl_sweep_transaction_intents_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_sweep_transaction_intents
    ADD CONSTRAINT fk_xrpl_sweep_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id) REFERENCES public.evm_sweep_signed_transaction_intents(id, evm_sweep_leg_execution_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: xrpl_transaction_intents fk_xrpl_transaction_intents_intent; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_transaction_intents
    ADD CONSTRAINT fk_xrpl_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id) REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: xrpl_trust_lines fk_xrpl_trust_lines_asset; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_trust_lines
    ADD CONSTRAINT fk_xrpl_trust_lines_asset FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;

--
-- Name: history_backfill_jobs history_backfill_jobs_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.history_backfill_jobs
    ADD CONSTRAINT history_backfill_jobs_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: history_backfill_jobs history_backfill_jobs_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.history_backfill_jobs
    ADD CONSTRAINT history_backfill_jobs_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: history_backfill_jobs history_backfill_jobs_wallet_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.history_backfill_jobs
    ADD CONSTRAINT history_backfill_jobs_wallet_id_fkey FOREIGN KEY (wallet_id) REFERENCES public.wallets(id) ON DELETE RESTRICT;

--
-- Name: idempotency_keys idempotency_keys_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.idempotency_keys
    ADD CONSTRAINT idempotency_keys_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: outbound_canonical_reorg_cases outbound_canonical_reorg_cases_audit_event_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT outbound_canonical_reorg_cases_audit_event_id_fkey FOREIGN KEY (audit_event_id) REFERENCES public.audit_events(id) ON DELETE RESTRICT;

--
-- Name: outbound_canonical_reorg_cases outbound_canonical_reorg_cases_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT outbound_canonical_reorg_cases_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: outbound_canonical_reorg_cases outbound_canonical_reorg_cases_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_cases
    ADD CONSTRAINT outbound_canonical_reorg_cases_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: outbound_canonical_reorg_posting_links outbound_canonical_reorg_posting_links_case_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_posting_links
    ADD CONSTRAINT outbound_canonical_reorg_posting_links_case_id_fkey FOREIGN KEY (case_id) REFERENCES public.outbound_canonical_reorg_cases(id) ON DELETE RESTRICT;

--
-- Name: outbound_canonical_reorg_posting_links outbound_canonical_reorg_posting_links_posting_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_canonical_reorg_posting_links
    ADD CONSTRAINT outbound_canonical_reorg_posting_links_posting_id_fkey FOREIGN KEY (posting_id) REFERENCES public.project_asset_postings(id) ON DELETE RESTRICT;

--
-- Name: outbound_reconciliation_cases outbound_reconciliation_cases_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_reconciliation_cases
    ADD CONSTRAINT outbound_reconciliation_cases_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: outbound_reconciliation_cases outbound_reconciliation_cases_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_reconciliation_cases
    ADD CONSTRAINT outbound_reconciliation_cases_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: outbound_reconciliation_cases outbound_reconciliation_cases_resolution_audit_event_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbound_reconciliation_cases
    ADD CONSTRAINT outbound_reconciliation_cases_resolution_audit_event_id_fkey FOREIGN KEY (resolution_audit_event_id) REFERENCES public.audit_events(id) ON DELETE RESTRICT;

--
-- Name: outbox_events outbox_events_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.outbox_events
    ADD CONSTRAINT outbox_events_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: project_asset_accounts project_asset_accounts_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_accounts
    ADD CONSTRAINT project_asset_accounts_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: project_asset_accounts project_asset_accounts_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_accounts
    ADD CONSTRAINT project_asset_accounts_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: project_asset_postings project_asset_postings_audit_event_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_postings
    ADD CONSTRAINT project_asset_postings_audit_event_id_fkey FOREIGN KEY (audit_event_id) REFERENCES public.audit_events(id) ON DELETE RESTRICT;

--
-- Name: project_asset_postings project_asset_postings_reverses_posting_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_asset_postings
    ADD CONSTRAINT project_asset_postings_reverses_posting_id_fkey FOREIGN KEY (reverses_posting_id) REFERENCES public.project_asset_postings(id) ON DELETE RESTRICT;

--
-- Name: project_chain_transaction_roles project_chain_transaction_roles_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_chain_transaction_roles
    ADD CONSTRAINT project_chain_transaction_roles_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: project_chain_transactions project_chain_transactions_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.project_chain_transactions
    ADD CONSTRAINT project_chain_transactions_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: solana_sweep_transaction_intents solana_sweep_transaction_intents_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.solana_sweep_transaction_intents
    ADD CONSTRAINT solana_sweep_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: solana_transaction_intents solana_transaction_intents_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.solana_transaction_intents
    ADD CONSTRAINT solana_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: solana_transaction_intents solana_transaction_intents_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.solana_transaction_intents
    ADD CONSTRAINT solana_transaction_intents_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: sweeping_sessions sweeping_sessions_token_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.sweeping_sessions
    ADD CONSTRAINT sweeping_sessions_token_id_fkey FOREIGN KEY (token_id) REFERENCES public.tokens(id);

--
-- Name: sweeping_sessions sweeping_sessions_wallet_meta_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.sweeping_sessions
    ADD CONSTRAINT sweeping_sessions_wallet_meta_id_fkey FOREIGN KEY (wallet_meta_id) REFERENCES public.wallet_meta(id);

--
-- Name: sweeps sweeps_sweeping_session_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.sweeps
    ADD CONSTRAINT sweeps_sweeping_session_id_fkey FOREIGN KEY (sweeping_session_id) REFERENCES public.sweeping_sessions(id);

--
-- Name: sweeps sweeps_transaction_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.sweeps
    ADD CONSTRAINT sweeps_transaction_id_fkey FOREIGN KEY (transaction_id) REFERENCES public.transactions(id);

--
-- Name: tokens tokens_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.tokens
    ADD CONSTRAINT tokens_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id);

--
-- Name: tokens tokens_coin_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.tokens
    ADD CONSTRAINT tokens_coin_id_fkey FOREIGN KEY (coin_id) REFERENCES public.coins(id);

--
-- Name: transactions transactions_token_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.transactions
    ADD CONSTRAINT transactions_token_id_fkey FOREIGN KEY (token_id) REFERENCES public.tokens(id);

--
-- Name: tron_sweep_transaction_intents tron_sweep_transaction_intents_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.tron_sweep_transaction_intents
    ADD CONSTRAINT tron_sweep_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: tron_transaction_intents tron_transaction_intents_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.tron_transaction_intents
    ADD CONSTRAINT tron_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: tron_transaction_intents tron_transaction_intents_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.tron_transaction_intents
    ADD CONSTRAINT tron_transaction_intents_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: utxos utxos_transaction_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.utxos
    ADD CONSTRAINT utxos_transaction_id_fkey FOREIGN KEY (transaction_id) REFERENCES public.transactions(id);

--
-- Name: wallet_meta wallet_meta_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.wallet_meta
    ADD CONSTRAINT wallet_meta_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id);

--
-- Name: wallet_sync_cursors wallet_sync_cursors_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.wallet_sync_cursors
    ADD CONSTRAINT wallet_sync_cursors_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id);

--
-- Name: wallet_sync_cursors wallet_sync_cursors_token_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.wallet_sync_cursors
    ADD CONSTRAINT wallet_sync_cursors_token_id_fkey FOREIGN KEY (token_id) REFERENCES public.tokens(id);

--
-- Name: wallet_sync_cursors wallet_sync_cursors_wallet_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.wallet_sync_cursors
    ADD CONSTRAINT wallet_sync_cursors_wallet_id_fkey FOREIGN KEY (wallet_id) REFERENCES public.wallets(id);

--
-- Name: wallets wallets_meta_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.wallets
    ADD CONSTRAINT wallets_meta_id_fkey FOREIGN KEY (meta_id) REFERENCES public.wallet_meta(id);

--
-- Name: webhook_deliveries webhook_deliveries_outbox_event_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_outbox_event_id_fkey FOREIGN KEY (outbox_event_id) REFERENCES public.outbox_events(id) ON DELETE RESTRICT;

--
-- Name: webhook_deliveries webhook_deliveries_replayed_from_delivery_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.webhook_deliveries
    ADD CONSTRAINT webhook_deliveries_replayed_from_delivery_id_fkey FOREIGN KEY (replayed_from_delivery_id) REFERENCES public.webhook_deliveries(id) ON DELETE RESTRICT;

--
-- Name: webhook_endpoints webhook_endpoints_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.webhook_endpoints
    ADD CONSTRAINT webhook_endpoints_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: withdrawal_reservations withdrawal_reservations_settlement_posting_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawal_reservations
    ADD CONSTRAINT withdrawal_reservations_settlement_posting_id_fkey FOREIGN KEY (settlement_posting_id) REFERENCES public.project_asset_postings(id) ON DELETE RESTRICT;

--
-- Name: withdrawals withdrawals_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawals
    ADD CONSTRAINT withdrawals_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: withdrawals withdrawals_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.withdrawals
    ADD CONSTRAINT withdrawals_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: xrpl_account_reserves xrpl_account_reserves_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_account_reserves
    ADD CONSTRAINT xrpl_account_reserves_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: xrpl_supported_issuers xrpl_supported_issuers_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_supported_issuers
    ADD CONSTRAINT xrpl_supported_issuers_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: xrpl_sweep_account_reserves xrpl_sweep_account_reserves_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_sweep_account_reserves
    ADD CONSTRAINT xrpl_sweep_account_reserves_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: xrpl_sweep_transaction_intents xrpl_sweep_transaction_intents_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_sweep_transaction_intents
    ADD CONSTRAINT xrpl_sweep_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: xrpl_transaction_intents xrpl_transaction_intents_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_transaction_intents
    ADD CONSTRAINT xrpl_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: xrpl_transaction_intents xrpl_transaction_intents_project_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_transaction_intents
    ADD CONSTRAINT xrpl_transaction_intents_project_id_fkey FOREIGN KEY (project_id) REFERENCES public.projects(id) ON DELETE RESTRICT;

--
-- Name: xrpl_trust_lines xrpl_trust_lines_blockchain_id_fkey; Type: FK CONSTRAINT; Schema: public; Owner: fiatless_schema_owner
--

ALTER TABLE ONLY public.xrpl_trust_lines
    ADD CONSTRAINT xrpl_trust_lines_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;

--
-- Name: SCHEMA public; Type: ACL; Schema: -; Owner: fiatless_schema_owner
--

REVOKE USAGE ON SCHEMA public FROM PUBLIC;
GRANT USAGE ON SCHEMA public TO fiatless_runtime;
GRANT USAGE ON SCHEMA public TO fiatless_admin;
GRANT USAGE ON SCHEMA public TO fiatless_sweep_writer;

--
-- Name: FUNCTION acquire_evm_address_lane_lock(checked_blockchain_id uuid, checked_address text); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.acquire_evm_address_lane_lock(checked_blockchain_id uuid, checked_address text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.acquire_evm_address_lane_lock(checked_blockchain_id uuid, checked_address text) TO fiatless_sweep_writer;

--
-- Name: FUNCTION allocate_evm_account_nonce(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.allocate_evm_account_nonce() FROM PUBLIC;
GRANT ALL ON FUNCTION public.allocate_evm_account_nonce() TO fiatless_runtime;

--
-- Name: FUNCTION allocate_evm_sweep_account_nonce(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.allocate_evm_sweep_account_nonce() FROM PUBLIC;

--
-- Name: FUNCTION append_withdrawal_lifecycle_event(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.append_withdrawal_lifecycle_event() FROM PUBLIC;

--
-- Name: FUNCTION assert_bitcoin_reservation_release(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.assert_bitcoin_reservation_release() FROM PUBLIC;

--
-- Name: FUNCTION assert_bitcoin_reservation_totals(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.assert_bitcoin_reservation_totals() FROM PUBLIC;

--
-- Name: FUNCTION assert_bitcoin_utxo_reservation_network(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.assert_bitcoin_utxo_reservation_network() FROM PUBLIC;

--
-- Name: FUNCTION assert_evm_sweep_broadcast_state_consistency(checked_execution_id uuid); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.assert_evm_sweep_broadcast_state_consistency(checked_execution_id uuid) FROM PUBLIC;

--
-- Name: FUNCTION assert_evm_sweep_execution_parent_consistency(checked_session_id uuid); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.assert_evm_sweep_execution_parent_consistency(checked_session_id uuid) FROM PUBLIC;

--
-- Name: FUNCTION assert_evm_sweep_reservation_consistency(checked_session_id uuid); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.assert_evm_sweep_reservation_consistency(checked_session_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.assert_evm_sweep_reservation_consistency(checked_session_id uuid) TO fiatless_sweep_writer;

--
-- Name: FUNCTION assert_sweep_chain_identity_pairing(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.assert_sweep_chain_identity_pairing() FROM PUBLIC;

--
-- Name: FUNCTION assign_chain_transaction_canonicality_generation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.assign_chain_transaction_canonicality_generation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.assign_chain_transaction_canonicality_generation() TO fiatless_runtime;

--
-- Name: FUNCTION check_evm_sweep_broadcast_state_consistency(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.check_evm_sweep_broadcast_state_consistency() FROM PUBLIC;

--
-- Name: FUNCTION check_evm_sweep_execution_parent_consistency(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.check_evm_sweep_execution_parent_consistency() FROM PUBLIC;

--
-- Name: FUNCTION check_evm_sweep_reservation_consistency(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.check_evm_sweep_reservation_consistency() FROM PUBLIC;

--
-- Name: FUNCTION enforce_console_audit_namespace(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.enforce_console_audit_namespace() FROM PUBLIC;

--
-- Name: FUNCTION enforce_healthy_canonical_checkpoint_for_reservation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.enforce_healthy_canonical_checkpoint_for_reservation() FROM PUBLIC;

--
-- Name: FUNCTION enforce_history_backfill_deposit_wallet_identity(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.enforce_history_backfill_deposit_wallet_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.enforce_history_backfill_deposit_wallet_identity() TO fiatless_runtime;

--
-- Name: FUNCTION enforce_history_backfill_wallet_blockchain(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.enforce_history_backfill_wallet_blockchain() FROM PUBLIC;
GRANT ALL ON FUNCTION public.enforce_history_backfill_wallet_blockchain() TO fiatless_runtime;

--
-- Name: FUNCTION enforce_webhook_endpoint_quota(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.enforce_webhook_endpoint_quota() FROM PUBLIC;

--
-- Name: FUNCTION enforce_xrpl_sweep_native_plan_reserve(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.enforce_xrpl_sweep_native_plan_reserve() FROM PUBLIC;

--
-- Name: FUNCTION guard_evm_outbound_nonce_family(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.guard_evm_outbound_nonce_family() FROM PUBLIC;

--
-- Name: FUNCTION lock_project_asset_posting_account(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.lock_project_asset_posting_account() FROM PUBLIC;
GRANT ALL ON FUNCTION public.lock_project_asset_posting_account() TO fiatless_runtime;

--
-- Name: FUNCTION mirror_project_chain_transaction_compatibility(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.mirror_project_chain_transaction_compatibility() FROM PUBLIC;
GRANT ALL ON FUNCTION public.mirror_project_chain_transaction_compatibility() TO fiatless_runtime;

--
-- Name: FUNCTION mirror_project_chain_transaction_role(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.mirror_project_chain_transaction_role() FROM PUBLIC;
GRANT ALL ON FUNCTION public.mirror_project_chain_transaction_role() TO fiatless_runtime;

--
-- Name: FUNCTION protect_api_key_identity(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_api_key_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_api_key_identity() TO fiatless_runtime;

--
-- Name: FUNCTION protect_bitcoin_reservation_lifecycle(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_bitcoin_reservation_lifecycle() FROM PUBLIC;

--
-- Name: FUNCTION protect_bitcoin_sweep_broadcast_attempt(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_bitcoin_sweep_broadcast_attempt() FROM PUBLIC;

--
-- Name: FUNCTION protect_bitcoin_utxo_cursor(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_bitcoin_utxo_cursor() FROM PUBLIC;

--
-- Name: FUNCTION protect_bitcoin_utxo_lifecycle(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_bitcoin_utxo_lifecycle() FROM PUBLIC;

--
-- Name: FUNCTION protect_chain_event_observation_identity(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_chain_event_observation_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_chain_event_observation_identity() TO fiatless_runtime;

--
-- Name: FUNCTION protect_chain_ingest_conflict_identity(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_chain_ingest_conflict_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_chain_ingest_conflict_identity() TO fiatless_runtime;

--
-- Name: FUNCTION protect_chain_transaction_receipt_outcome(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_chain_transaction_receipt_outcome() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_chain_transaction_receipt_outcome() TO fiatless_runtime;

--
-- Name: FUNCTION protect_deposit_wallet_identity(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_deposit_wallet_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_deposit_wallet_identity() TO fiatless_runtime;

--
-- Name: FUNCTION protect_evm_nonce_allocation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_evm_nonce_allocation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_evm_nonce_allocation() TO fiatless_runtime;

--
-- Name: FUNCTION protect_evm_nonce_state(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_evm_nonce_state() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_evm_nonce_state() TO fiatless_runtime;

--
-- Name: FUNCTION protect_evm_sweep_broadcast_attempt(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_evm_sweep_broadcast_attempt() FROM PUBLIC;

--
-- Name: FUNCTION protect_evm_sweep_canonical_reorg_case(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_evm_sweep_canonical_reorg_case() FROM PUBLIC;

--
-- Name: FUNCTION protect_evm_sweep_fee_reservation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_evm_sweep_fee_reservation() FROM PUBLIC;

--
-- Name: FUNCTION protect_evm_sweep_fee_settlement(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_evm_sweep_fee_settlement() FROM PUBLIC;

--
-- Name: FUNCTION protect_evm_sweep_item_pre_sign_lifecycle(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle() FROM PUBLIC;

--
-- Name: FUNCTION protect_evm_sweep_leg_execution(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_evm_sweep_leg_execution() FROM PUBLIC;

--
-- Name: FUNCTION protect_evm_sweep_nonce_allocation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_evm_sweep_nonce_allocation() FROM PUBLIC;

--
-- Name: FUNCTION protect_evm_sweep_reconciliation_case(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_evm_sweep_reconciliation_case() FROM PUBLIC;

--
-- Name: FUNCTION protect_evm_sweep_session_pre_sign_lifecycle(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle() FROM PUBLIC;

--
-- Name: FUNCTION protect_history_backfill_job_identity(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_history_backfill_job_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_history_backfill_job_identity() TO fiatless_runtime;

--
-- Name: FUNCTION protect_idempotency_key_identity(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_idempotency_key_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_idempotency_key_identity() TO fiatless_runtime;

--
-- Name: FUNCTION protect_outbound_broadcast_attempt(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_outbound_broadcast_attempt() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_outbound_broadcast_attempt() TO fiatless_runtime;

--
-- Name: FUNCTION protect_outbound_canonical_reorg_case(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_outbound_canonical_reorg_case() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_outbound_canonical_reorg_case() TO fiatless_runtime;

--
-- Name: FUNCTION protect_outbound_reconciliation_case(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_outbound_reconciliation_case() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_outbound_reconciliation_case() TO fiatless_runtime;

--
-- Name: FUNCTION protect_outbox_event_identity(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_outbox_event_identity() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_outbox_event_identity() TO fiatless_runtime;

--
-- Name: FUNCTION protect_project_asset_account(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_project_asset_account() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_project_asset_account() TO fiatless_runtime;

--
-- Name: FUNCTION protect_webhook_delivery(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_webhook_delivery() FROM PUBLIC;

--
-- Name: FUNCTION protect_webhook_endpoint(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_webhook_endpoint() FROM PUBLIC;

--
-- Name: FUNCTION protect_withdrawal_identity_and_lifecycle(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_withdrawal_identity_and_lifecycle() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_withdrawal_identity_and_lifecycle() TO fiatless_runtime;

--
-- Name: FUNCTION protect_withdrawal_lease_fence(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_withdrawal_lease_fence() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_withdrawal_lease_fence() TO fiatless_runtime;

--
-- Name: FUNCTION protect_withdrawal_reservation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_withdrawal_reservation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_withdrawal_reservation() TO fiatless_runtime;

--
-- Name: FUNCTION protect_xrpl_account_reserve(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_xrpl_account_reserve() FROM PUBLIC;

--
-- Name: FUNCTION protect_xrpl_supported_issuer(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_xrpl_supported_issuer() FROM PUBLIC;

--
-- Name: FUNCTION protect_xrpl_trust_line(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.protect_xrpl_trust_line() FROM PUBLIC;

--
-- Name: FUNCTION reject_asset_allowlist_revision_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_asset_allowlist_revision_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_asset_allowlist_revision_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_audit_event_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_audit_event_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_audit_event_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_bitcoin_sweep_intent_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_bitcoin_sweep_intent_mutation() FROM PUBLIC;

--
-- Name: FUNCTION reject_bitcoin_sweep_link_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_bitcoin_sweep_link_mutation() FROM PUBLIC;

--
-- Name: FUNCTION reject_bitcoin_transaction_intent_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_bitcoin_transaction_intent_mutation() FROM PUBLIC;

--
-- Name: FUNCTION reject_blockchain_codec_identity_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_blockchain_codec_identity_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_blockchain_codec_identity_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_chain_asset_identity_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_chain_asset_identity_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_chain_asset_identity_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_chain_codec_identity_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_chain_codec_identity_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_chain_codec_identity_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_chain_runtime_identity_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_chain_runtime_identity_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_chain_runtime_identity_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_chain_signer_binding_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_chain_signer_binding_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_chain_signer_binding_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_confirmation_policy_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_confirmation_policy_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_confirmation_policy_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_deposit_requested_asset_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_deposit_requested_asset_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_deposit_requested_asset_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_evm_sweep_balance_observation_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_evm_sweep_balance_observation_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_evm_sweep_balance_observation_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_evm_sweep_canonical_reorg_account_fence_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_evm_sweep_canonical_reorg_account_fence_mutation() FROM PUBLIC;

--
-- Name: FUNCTION reject_evm_sweep_erc20_balance_observation_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_evm_sweep_erc20_balance_observation_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_evm_sweep_erc20_balance_observation_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_evm_sweep_erc20_plan_leg_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_evm_sweep_erc20_plan_leg_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_evm_sweep_erc20_plan_leg_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_evm_sweep_erc20_plan_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_evm_sweep_erc20_plan_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_evm_sweep_erc20_plan_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_evm_sweep_native_plan_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_evm_sweep_native_plan_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_evm_sweep_native_plan_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_evm_sweep_signed_intent_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_evm_sweep_signed_intent_mutation() FROM PUBLIC;

--
-- Name: FUNCTION reject_evm_sweep_transaction_link_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_evm_sweep_transaction_link_mutation() FROM PUBLIC;

--
-- Name: FUNCTION reject_fiatless_sweep_writer_lock_ticket_update(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update() FROM PUBLIC;

--
-- Name: FUNCTION reject_history_backfill_job_asset_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_history_backfill_job_asset_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_history_backfill_job_asset_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_outbound_canonical_reorg_link_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_outbound_canonical_reorg_link_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_outbound_canonical_reorg_link_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_project_asset_account_closure_v1(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_project_asset_account_closure_v1() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_project_asset_account_closure_v1() TO fiatless_runtime;

--
-- Name: FUNCTION reject_project_asset_posting_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_project_asset_posting_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_project_asset_posting_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_project_chain_transaction_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_project_chain_transaction_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_project_chain_transaction_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_release_of_signed_bitcoin_reservation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_release_of_signed_bitcoin_reservation() FROM PUBLIC;

--
-- Name: FUNCTION reject_signed_transaction_intent_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_signed_transaction_intent_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_signed_transaction_intent_mutation() TO fiatless_runtime;

--
-- Name: FUNCTION reject_solana_sweep_transaction_intent_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_solana_sweep_transaction_intent_mutation() FROM PUBLIC;

--
-- Name: FUNCTION reject_solana_transaction_intent_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_solana_transaction_intent_mutation() FROM PUBLIC;

--
-- Name: FUNCTION reject_tron_sweep_transaction_intent_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_tron_sweep_transaction_intent_mutation() FROM PUBLIC;

--
-- Name: FUNCTION reject_tron_transaction_intent_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_tron_transaction_intent_mutation() FROM PUBLIC;

--
-- Name: FUNCTION reject_xrpl_sweep_account_reserve_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_xrpl_sweep_account_reserve_mutation() FROM PUBLIC;

--
-- Name: FUNCTION reject_xrpl_sweep_transaction_intent_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_xrpl_sweep_transaction_intent_mutation() FROM PUBLIC;

--
-- Name: FUNCTION reject_xrpl_transaction_intent_mutation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.reject_xrpl_transaction_intent_mutation() FROM PUBLIC;

--
-- Name: FUNCTION validate_bitcoin_sweep_run_reservation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_bitcoin_sweep_run_reservation() FROM PUBLIC;

--
-- Name: FUNCTION validate_chain_block_confirmation_links(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_chain_block_confirmation_links() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_chain_block_confirmation_links() TO fiatless_runtime;

--
-- Name: FUNCTION validate_chain_transaction_snapshot(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_chain_transaction_snapshot() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_chain_transaction_snapshot() TO fiatless_runtime;

--
-- Name: FUNCTION validate_deposit_requested_asset_state(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_deposit_requested_asset_state() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_deposit_requested_asset_state() TO fiatless_runtime;

--
-- Name: FUNCTION validate_deposit_wallet_attachment(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_deposit_wallet_attachment() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_deposit_wallet_attachment() TO fiatless_runtime;

--
-- Name: FUNCTION validate_evm_nonce_state_network(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_evm_nonce_state_network() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_evm_nonce_state_network() TO fiatless_runtime;

--
-- Name: FUNCTION validate_evm_sweep_canonical_reorg_case_fences(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences() FROM PUBLIC;

--
-- Name: FUNCTION validate_history_backfill_job_asset_snapshot(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_history_backfill_job_asset_snapshot() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_history_backfill_job_asset_snapshot() TO fiatless_runtime;

--
-- Name: FUNCTION validate_new_bitcoin_sweep_broadcast_attempt(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_bitcoin_sweep_intent(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_bitcoin_sweep_intent() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_bitcoin_transaction_intent(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_bitcoin_transaction_intent() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_evm_sweep_broadcast_attempt(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_broadcast_attempt() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_evm_sweep_canonical_reorg_account_fence(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_evm_sweep_canonical_reorg_case(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_canonical_reorg_case() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_evm_sweep_fee_reservation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_fee_reservation() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_evm_sweep_leg_execution(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_leg_execution() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_evm_sweep_reconciliation_case(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_reconciliation_case() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_evm_sweep_signed_intent(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_signed_intent() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_evm_sweep_transaction_link(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_evm_sweep_transaction_link() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_outbound_broadcast_attempt(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_outbound_broadcast_attempt() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_outbound_broadcast_attempt() TO fiatless_runtime;

--
-- Name: FUNCTION validate_new_outbound_canonical_reorg_account_fence(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_outbound_canonical_reorg_account_fence() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_outbound_canonical_reorg_account_fence() TO fiatless_runtime;

--
-- Name: FUNCTION validate_new_outbound_canonical_reorg_case(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_outbound_canonical_reorg_case() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_outbound_canonical_reorg_case() TO fiatless_runtime;

--
-- Name: FUNCTION validate_new_outbound_canonical_reorg_posting_link(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_outbound_canonical_reorg_posting_link() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_outbound_canonical_reorg_posting_link() TO fiatless_runtime;

--
-- Name: FUNCTION validate_new_outbound_reconciliation_case(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_outbound_reconciliation_case() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_outbound_reconciliation_case() TO fiatless_runtime;

--
-- Name: FUNCTION validate_new_solana_sweep_transaction_intent(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_solana_sweep_transaction_intent() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_solana_transaction_intent(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_solana_transaction_intent() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_tron_sweep_transaction_intent(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_tron_sweep_transaction_intent() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_tron_transaction_intent(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_tron_transaction_intent() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_webhook_delivery(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_webhook_delivery() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_withdrawal_reservation(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_withdrawal_reservation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_withdrawal_reservation() TO fiatless_runtime;

--
-- Name: FUNCTION validate_new_xrpl_sweep_account_reserve(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_xrpl_sweep_account_reserve() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_xrpl_sweep_transaction_intent(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_xrpl_sweep_transaction_intent() FROM PUBLIC;

--
-- Name: FUNCTION validate_new_xrpl_transaction_intent(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_new_xrpl_transaction_intent() FROM PUBLIC;

--
-- Name: FUNCTION validate_outbound_canonical_reorg_account_state(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_outbound_canonical_reorg_account_state() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_outbound_canonical_reorg_account_state() TO fiatless_runtime;

--
-- Name: FUNCTION validate_outbound_canonical_reorg_case_fences(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_outbound_canonical_reorg_case_fences() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_outbound_canonical_reorg_case_fences() TO fiatless_runtime;

--
-- Name: FUNCTION validate_outbound_exact_asset_amount(checked_chain_asset_id uuid, checked_blockchain_id uuid, checked_amount numeric, checked_raw_amount text); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_outbound_exact_asset_amount(checked_chain_asset_id uuid, checked_blockchain_id uuid, checked_amount numeric, checked_raw_amount text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_outbound_exact_asset_amount(checked_chain_asset_id uuid, checked_blockchain_id uuid, checked_amount numeric, checked_raw_amount text) TO fiatless_runtime;

--
-- Name: FUNCTION validate_project_asset_posting_reference(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_project_asset_posting_reference() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_project_asset_posting_reference() TO fiatless_runtime;

--
-- Name: FUNCTION validate_signed_transaction_intent(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_signed_transaction_intent() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_signed_transaction_intent() TO fiatless_runtime;

--
-- Name: FUNCTION validate_withdrawal_asset_and_amount(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_withdrawal_asset_and_amount() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_withdrawal_asset_and_amount() TO fiatless_runtime;

--
-- Name: FUNCTION validate_withdrawal_confirmation_project_link(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_withdrawal_confirmation_project_link() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_withdrawal_confirmation_project_link() TO fiatless_runtime;

--
-- Name: FUNCTION validate_xrpl_issued_asset_issuer(); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.validate_xrpl_issued_asset_issuer() FROM PUBLIC;

--
-- Name: FUNCTION xrpl_account_can_fund_trust_line(checked_blockchain_id uuid, checked_address text); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.xrpl_account_can_fund_trust_line(checked_blockchain_id uuid, checked_address text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.xrpl_account_can_fund_trust_line(checked_blockchain_id uuid, checked_address text) TO fiatless_runtime;

--
-- Name: FUNCTION xrpl_account_spendable_drops(checked_blockchain_id uuid, checked_address text); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.xrpl_account_spendable_drops(checked_blockchain_id uuid, checked_address text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.xrpl_account_spendable_drops(checked_blockchain_id uuid, checked_address text) TO fiatless_runtime;

--
-- Name: FUNCTION xrpl_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.xrpl_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.xrpl_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) TO fiatless_runtime;

--
-- Name: FUNCTION xrpl_trust_line_refusal(checked_blockchain_id uuid, checked_address text, checked_chain_asset_id uuid, needed numeric, direction text); Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

REVOKE ALL ON FUNCTION public.xrpl_trust_line_refusal(checked_blockchain_id uuid, checked_address text, checked_chain_asset_id uuid, needed numeric, direction text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.xrpl_trust_line_refusal(checked_blockchain_id uuid, checked_address text, checked_chain_asset_id uuid, needed numeric, direction text) TO fiatless_runtime;

--
-- Name: TABLE chain_runtime_identities; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_runtime_identities TO fiatless_runtime;
GRANT SELECT ON TABLE public.chain_runtime_identities TO fiatless_sweep_writer;

--
-- Name: COLUMN chain_runtime_identities.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(blockchain_id) ON TABLE public.chain_runtime_identities TO fiatless_sweep_writer;

--
-- Name: TABLE chain_signer_bindings; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_signer_bindings TO fiatless_runtime;
GRANT SELECT ON TABLE public.chain_signer_bindings TO fiatless_sweep_writer;

--
-- Name: COLUMN chain_signer_bindings.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(blockchain_id) ON TABLE public.chain_signer_bindings TO fiatless_sweep_writer;

--
-- Name: TABLE evm_nonce_allocations; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.evm_nonce_allocations TO fiatless_runtime;

--
-- Name: TABLE evm_sweep_erc20_plan_legs; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_runtime;
GRANT SELECT ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id),UPDATE(id) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.erc20_plan_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(erc20_plan_id) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.ordinal; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(ordinal) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.kind; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(kind) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.depends_on_leg_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(depends_on_leg_id) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.from_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(from_address) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.to_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(to_address) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.value_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(value_atomic) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.calldata; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(calldata) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.calldata_digest; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(calldata_digest) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.fee_observed_block_position; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_observed_block_position) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.fee_observed_block_hash; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_observed_block_hash) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.fee_observed_base_fee_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_observed_base_fee_atomic) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.fee_provider; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_provider) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.fee_mode; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_mode) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.gas_limit; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(gas_limit) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.legacy_gas_price_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(legacy_gas_price_atomic) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.max_priority_fee_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(max_priority_fee_atomic) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.max_fee_per_gas_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(max_fee_per_gas_atomic) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plan_legs.maximum_fee_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(maximum_fee_atomic) ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_fee_reservations; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.evm_sweep_item_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_item_id) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.project_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(project_id) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.native_chain_asset_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(native_chain_asset_id) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.project_asset_account_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(project_asset_account_id) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.native_plan_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(native_plan_id) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.erc20_plan_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(erc20_plan_id) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.plan_generation; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(plan_generation) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.amount; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(amount) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.raw_amount; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(raw_amount) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.reservation_token; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(reservation_token) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.reserved_by; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(reserved_by) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.status; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(status),UPDATE(status) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.release_reason_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(release_reason_code) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.released_by; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(released_by) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.terminal_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(terminal_at) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.updated_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(updated_at),UPDATE(updated_at) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_reservations.settlement_posting_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(settlement_posting_id) ON TABLE public.evm_sweep_fee_reservations TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_leg_executions; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.evm_sweep_item_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_item_id) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.session_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(session_id) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.project_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(project_id) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.chain_asset_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(chain_asset_id) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.fee_reservation_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_reservation_id) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.native_plan_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(native_plan_id) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.erc20_plan_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(erc20_plan_id) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.erc20_plan_leg_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(erc20_plan_leg_id) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.plan_generation; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(plan_generation) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.leg_ordinal; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(leg_ordinal) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.kind; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(kind) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.source_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(source_address) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.destination_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(destination_address) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.status; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(status),UPDATE(status) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.lease_owner; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(lease_owner) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.lease_acquired_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(lease_acquired_at) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.lease_expires_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(lease_expires_at) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.lease_fencing_token; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(lease_fencing_token),UPDATE(lease_fencing_token) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.attempt_count; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(attempt_count),UPDATE(attempt_count) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.max_attempts; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(max_attempts) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.last_attempt_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(last_attempt_at) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.failure_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(failure_code) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.attention_reason_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(attention_reason_code) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.attention_requested_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(attention_requested_at) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.cancelled_by; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(cancelled_by) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.cancel_reason_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(cancel_reason_code) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.cancelled_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(cancelled_at) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.created_by; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_by) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.metadata; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(metadata),UPDATE(metadata) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_leg_executions.updated_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(updated_at),UPDATE(updated_at) ON TABLE public.evm_sweep_leg_executions TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_native_plans; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_native_plans TO fiatless_runtime;
GRANT SELECT ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id),UPDATE(id) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.evm_sweep_item_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_item_id) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.balance_observation_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(balance_observation_id) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.chain_asset_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(chain_asset_id) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.outcome; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(outcome) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.source_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(source_address) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.destination_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(destination_address) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.eip155_chain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(eip155_chain_id) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.sweep_policy_digest; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(sweep_policy_digest) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.balance_ceiling_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(balance_ceiling_atomic) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.minimum_sweep_amount_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(minimum_sweep_amount_atomic) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.retain_amount_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(retain_amount_atomic) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.fee_policy; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_policy) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.fee_mode; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_mode) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.fee_policy_digest; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_policy_digest) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.fee_provider; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_provider) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.fee_observed_block_position; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_observed_block_position) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.fee_observed_block_hash; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_observed_block_hash) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.fee_observed_base_fee_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_observed_base_fee_atomic) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.gas_limit; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(gas_limit) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.legacy_gas_price_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(legacy_gas_price_atomic) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.max_priority_fee_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(max_priority_fee_atomic) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.max_fee_per_gas_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(max_fee_per_gas_atomic) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.maximum_fee_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(maximum_fee_atomic) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.amount_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(amount_atomic) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.planned_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(planned_at) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.plan_generation; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(plan_generation) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_native_plans.fee_quote_started_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_quote_started_at) ON TABLE public.evm_sweep_native_plans TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_nonce_allocations; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.nonce_state_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(nonce_state_id) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(address) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.evm_sweep_leg_execution_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_leg_execution_id) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.execution_fencing_token; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(execution_fencing_token) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.generation; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(generation) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.allocated_by; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(allocated_by) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.status; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(status),UPDATE(status) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.signed_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signed_at),UPDATE(signed_at) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.broadcast_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(broadcast_at),UPDATE(broadcast_at) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.terminal_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(terminal_at),UPDATE(terminal_at) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.metadata; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(metadata),UPDATE(metadata) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_nonce_allocations.updated_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(updated_at),UPDATE(updated_at) ON TABLE public.evm_sweep_nonce_allocations TO fiatless_sweep_writer;

--
-- Name: TABLE withdrawals; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.withdrawals TO fiatless_runtime;
GRANT SELECT ON TABLE public.withdrawals TO fiatless_admin;

--
-- Name: TABLE active_evm_address_lanes; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.active_evm_address_lanes TO fiatless_runtime;
GRANT SELECT ON TABLE public.active_evm_address_lanes TO fiatless_sweep_writer;

--
-- Name: TABLE active_evm_nonce_lanes; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.active_evm_nonce_lanes TO fiatless_runtime;
GRANT SELECT ON TABLE public.active_evm_nonce_lanes TO fiatless_sweep_writer;

--
-- Name: TABLE withdrawal_reservations; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.withdrawal_reservations TO fiatless_runtime;

--
-- Name: TABLE active_project_asset_holds; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.active_project_asset_holds TO fiatless_runtime;
GRANT SELECT ON TABLE public.active_project_asset_holds TO fiatless_sweep_writer;

--
-- Name: TABLE admin_users; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.admin_users TO fiatless_admin;

--
-- Name: TABLE api_keys; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.api_keys TO fiatless_runtime;

--
-- Name: TABLE api_rate_limit_counters; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.api_rate_limit_counters TO fiatless_runtime;

--
-- Name: TABLE asset_allowlist_revisions; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.asset_allowlist_revisions TO fiatless_runtime;
GRANT SELECT ON TABLE public.asset_allowlist_revisions TO fiatless_sweep_writer;

--
-- Name: TABLE audit_events; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.audit_events TO fiatless_runtime;
GRANT SELECT,INSERT ON TABLE public.audit_events TO fiatless_admin;

--
-- Name: TABLE bitcoin_sweep_broadcast_attempts; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,UPDATE ON TABLE public.bitcoin_sweep_broadcast_attempts TO fiatless_runtime;

--
-- Name: TABLE bitcoin_sweep_intents; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT ON TABLE public.bitcoin_sweep_intents TO fiatless_runtime;

--
-- Name: TABLE bitcoin_sweep_runs; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,UPDATE ON TABLE public.bitcoin_sweep_runs TO fiatless_runtime;

--
-- Name: TABLE bitcoin_sweep_transaction_links; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT ON TABLE public.bitcoin_sweep_transaction_links TO fiatless_runtime;

--
-- Name: TABLE bitcoin_transaction_intents; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT ON TABLE public.bitcoin_transaction_intents TO fiatless_runtime;

--
-- Name: TABLE bitcoin_utxo_ingestion_cursors; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,UPDATE ON TABLE public.bitcoin_utxo_ingestion_cursors TO fiatless_runtime;

--
-- Name: TABLE bitcoin_utxo_reservations; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,UPDATE ON TABLE public.bitcoin_utxo_reservations TO fiatless_runtime;
GRANT SELECT,INSERT,UPDATE ON TABLE public.bitcoin_utxo_reservations TO fiatless_sweep_writer;

--
-- Name: TABLE bitcoin_utxos; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,UPDATE ON TABLE public.bitcoin_utxos TO fiatless_runtime;
GRANT SELECT,UPDATE ON TABLE public.bitcoin_utxos TO fiatless_sweep_writer;

--
-- Name: TABLE blockchain_parses; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.blockchain_parses TO fiatless_runtime;

--
-- Name: TABLE blockchains; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.blockchains TO fiatless_runtime;
GRANT SELECT ON TABLE public.blockchains TO fiatless_admin;
GRANT SELECT ON TABLE public.blockchains TO fiatless_sweep_writer;

--
-- Name: COLUMN blockchains.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(id) ON TABLE public.blockchains TO fiatless_sweep_writer;

--
-- Name: TABLE chain_asset_states; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_asset_states TO fiatless_runtime;
GRANT SELECT ON TABLE public.chain_asset_states TO fiatless_sweep_writer;

--
-- Name: COLUMN chain_asset_states.chain_asset_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(chain_asset_id) ON TABLE public.chain_asset_states TO fiatless_sweep_writer;

--
-- Name: TABLE chain_assets; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_assets TO fiatless_runtime;
GRANT SELECT ON TABLE public.chain_assets TO fiatless_sweep_writer;

--
-- Name: COLUMN chain_assets.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(id) ON TABLE public.chain_assets TO fiatless_sweep_writer;

--
-- Name: TABLE chain_blocks; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_blocks TO fiatless_runtime;
GRANT SELECT ON TABLE public.chain_blocks TO fiatless_sweep_writer;

--
-- Name: COLUMN chain_blocks.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(id) ON TABLE public.chain_blocks TO fiatless_sweep_writer;

--
-- Name: TABLE chain_effects; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_effects TO fiatless_runtime;
GRANT SELECT ON TABLE public.chain_effects TO fiatless_sweep_writer;

--
-- Name: TABLE chain_event_observations; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_event_observations TO fiatless_runtime;

--
-- Name: TABLE chain_events; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_events TO fiatless_runtime;
GRANT SELECT ON TABLE public.chain_events TO fiatless_sweep_writer;

--
-- Name: TABLE chain_ingest_conflicts; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_ingest_conflicts TO fiatless_runtime;

--
-- Name: TABLE chain_sync_checkpoints; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_sync_checkpoints TO fiatless_runtime;
GRANT SELECT ON TABLE public.chain_sync_checkpoints TO fiatless_sweep_writer;
GRANT SELECT ON TABLE public.chain_sync_checkpoints TO fiatless_admin;

--
-- Name: COLUMN chain_sync_checkpoints.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(id) ON TABLE public.chain_sync_checkpoints TO fiatless_sweep_writer;

--
-- Name: TABLE chain_transactions; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_transactions TO fiatless_runtime;
GRANT SELECT ON TABLE public.chain_transactions TO fiatless_admin;
GRANT SELECT ON TABLE public.chain_transactions TO fiatless_sweep_writer;

--
-- Name: TABLE chains; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chains TO fiatless_runtime;
GRANT SELECT ON TABLE public.chains TO fiatless_admin;
GRANT SELECT ON TABLE public.chains TO fiatless_sweep_writer;

--
-- Name: COLUMN chains.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(id) ON TABLE public.chains TO fiatless_sweep_writer;

--
-- Name: TABLE coins; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.coins TO fiatless_runtime;
GRANT SELECT ON TABLE public.coins TO fiatless_admin;

--
-- Name: TABLE confirmation_policies; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.confirmation_policies TO fiatless_runtime;
GRANT SELECT ON TABLE public.confirmation_policies TO fiatless_sweep_writer;

--
-- Name: COLUMN confirmation_policies.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(id) ON TABLE public.confirmation_policies TO fiatless_sweep_writer;

--
-- Name: TABLE confirmation_policy_heads; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.confirmation_policy_heads TO fiatless_runtime;
GRANT SELECT ON TABLE public.confirmation_policy_heads TO fiatless_admin;
GRANT SELECT ON TABLE public.confirmation_policy_heads TO fiatless_sweep_writer;

--
-- Name: COLUMN confirmation_policy_heads.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(blockchain_id) ON TABLE public.confirmation_policy_heads TO fiatless_sweep_writer;

--
-- Name: TABLE deposit_wallet_requested_assets; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.deposit_wallet_requested_assets TO fiatless_runtime;
GRANT SELECT ON TABLE public.deposit_wallet_requested_assets TO fiatless_sweep_writer;

--
-- Name: COLUMN deposit_wallet_requested_assets.deposit_wallet_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(deposit_wallet_id) ON TABLE public.deposit_wallet_requested_assets TO fiatless_sweep_writer;

--
-- Name: TABLE deposit_wallets; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.deposit_wallets TO fiatless_runtime;
GRANT SELECT ON TABLE public.deposit_wallets TO fiatless_sweep_writer;
GRANT SELECT ON TABLE public.deposit_wallets TO fiatless_admin;

--
-- Name: COLUMN deposit_wallets.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(id) ON TABLE public.deposit_wallets TO fiatless_sweep_writer;

--
-- Name: TABLE evm_account_nonce_states; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.evm_account_nonce_states TO fiatless_runtime;
GRANT SELECT ON TABLE public.evm_account_nonce_states TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_account_nonce_states.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id) ON TABLE public.evm_account_nonce_states TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_account_nonce_states.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_account_nonce_states TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_account_nonce_states.address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(address) ON TABLE public.evm_account_nonce_states TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_account_nonce_states.next_nonce; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(next_nonce),UPDATE(next_nonce) ON TABLE public.evm_account_nonce_states TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_account_nonce_states.observed_pending_nonce; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(observed_pending_nonce),UPDATE(observed_pending_nonce) ON TABLE public.evm_account_nonce_states TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_account_nonce_states.observed_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(observed_at),UPDATE(observed_at) ON TABLE public.evm_account_nonce_states TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_account_nonce_states.observed_block_position; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(observed_block_position),UPDATE(observed_block_position) ON TABLE public.evm_account_nonce_states TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_account_nonce_states.version; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(version),UPDATE(version) ON TABLE public.evm_account_nonce_states TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_account_nonce_states.metadata; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(metadata),UPDATE(metadata) ON TABLE public.evm_account_nonce_states TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_account_nonce_states.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.evm_account_nonce_states TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_account_nonce_states.updated_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(updated_at),UPDATE(updated_at) ON TABLE public.evm_account_nonce_states TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_balance_observations; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_balance_observations TO fiatless_runtime;
GRANT SELECT ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id),UPDATE(id) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.evm_sweep_item_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_item_id) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.checkpoint_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(checkpoint_id) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.checkpoint_version; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(checkpoint_version) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.confirmation_policy_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(confirmation_policy_id) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.confirmation_policy_version; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(confirmation_policy_version) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.block_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(block_id) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.block_position; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(block_position) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.block_hash; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(block_hash) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.source_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(source_address) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.eip155_chain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(eip155_chain_id) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.provider; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(provider) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.confirmed_effects_balance_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(confirmed_effects_balance_atomic) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.node_balance_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(node_balance_atomic) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_balance_observations.observed_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(observed_at) ON TABLE public.evm_sweep_balance_observations TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_broadcast_attempts; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.signed_transaction_intent_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signed_transaction_intent_id) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.evm_sweep_leg_execution_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_leg_execution_id) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.attempt_number; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(attempt_number) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.attempt_token; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(attempt_token) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.execution_fencing_token; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(execution_fencing_token) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.reconciliation_case_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(reconciliation_case_id) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.reconciliation_fencing_token; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(reconciliation_fencing_token) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.provider; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(provider) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.worker_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(worker_id) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.status; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(status),UPDATE(status) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.safe_context; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(safe_context),UPDATE(safe_context) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.started_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(started_at) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.provider_reference; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(provider_reference) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.safe_error_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(safe_error_code) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.completed_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(completed_at) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_broadcast_attempts.updated_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(updated_at),UPDATE(updated_at) ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_canonical_reorg_account_fences; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT ON TABLE public.evm_sweep_canonical_reorg_account_fences TO fiatless_runtime;
GRANT SELECT ON TABLE public.evm_sweep_canonical_reorg_account_fences TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_canonical_reorg_cases; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,UPDATE ON TABLE public.evm_sweep_canonical_reorg_cases TO fiatless_runtime;
GRANT SELECT ON TABLE public.evm_sweep_canonical_reorg_cases TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_erc20_balance_observations; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_runtime;
GRANT SELECT ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id),UPDATE(id) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.evm_sweep_item_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_item_id) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.token_chain_asset_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(token_chain_asset_id) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.native_chain_asset_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(native_chain_asset_id) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.checkpoint_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(checkpoint_id) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.checkpoint_version; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(checkpoint_version) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.confirmation_policy_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(confirmation_policy_id) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.confirmation_policy_version; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(confirmation_policy_version) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.block_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(block_id) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.block_position; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(block_position) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.block_hash; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(block_hash) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.source_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(source_address) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.token_contract_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(token_contract_address) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.eip155_chain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(eip155_chain_id) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.provider; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(provider) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.confirmed_effects_token_balance_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(confirmed_effects_token_balance_atomic) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.node_token_balance_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(node_token_balance_atomic) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.confirmed_effects_native_balance_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(confirmed_effects_native_balance_atomic) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.node_native_balance_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(node_native_balance_atomic) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_balance_observations.observed_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(observed_at) ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_erc20_plans; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_erc20_plans TO fiatless_runtime;
GRANT SELECT ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id),UPDATE(id) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.evm_sweep_item_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_item_id) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.erc20_balance_observation_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(erc20_balance_observation_id) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.token_chain_asset_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(token_chain_asset_id) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.native_chain_asset_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(native_chain_asset_id) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.token_contract_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(token_contract_address) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.source_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(source_address) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.treasury_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(treasury_address) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.eip155_chain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(eip155_chain_id) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.sweep_policy_digest; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(sweep_policy_digest) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.token_balance_ceiling_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(token_balance_ceiling_atomic) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.native_balance_ceiling_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(native_balance_ceiling_atomic) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.minimum_sweep_amount_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(minimum_sweep_amount_atomic) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.retain_amount_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(retain_amount_atomic) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.token_amount_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(token_amount_atomic) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.fee_policy; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_policy) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.fee_policy_digest; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_policy_digest) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.outcome; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(outcome) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.aggregate_maximum_fee_atomic; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(aggregate_maximum_fee_atomic) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.planned_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(planned_at) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.plan_generation; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(plan_generation) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_erc20_plans.fee_quote_started_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_quote_started_at) ON TABLE public.evm_sweep_erc20_plans TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_fee_settlements; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_fee_settlements TO fiatless_sweep_writer;
GRANT SELECT ON TABLE public.evm_sweep_fee_settlements TO fiatless_runtime;

--
-- Name: COLUMN evm_sweep_fee_settlements.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id) ON TABLE public.evm_sweep_fee_settlements TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_settlements.fee_reservation_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_reservation_id) ON TABLE public.evm_sweep_fee_settlements TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_settlements.evm_sweep_leg_execution_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_leg_execution_id) ON TABLE public.evm_sweep_fee_settlements TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_settlements.project_asset_posting_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(project_asset_posting_id) ON TABLE public.evm_sweep_fee_settlements TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_settlements.project_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(project_id) ON TABLE public.evm_sweep_fee_settlements TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_settlements.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_fee_settlements TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_settlements.amount; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(amount) ON TABLE public.evm_sweep_fee_settlements TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_settlements.settled_by; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(settled_by) ON TABLE public.evm_sweep_fee_settlements TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_settlements.settled_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(settled_at) ON TABLE public.evm_sweep_fee_settlements TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_fee_settlements.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.evm_sweep_fee_settlements TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_items; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_items TO fiatless_runtime;
GRANT SELECT ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.session_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(session_id) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.project_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(project_id) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.chain_asset_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(chain_asset_id) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.deposit_wallet_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(deposit_wallet_id) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.source_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(source_address) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.derivation_path; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(derivation_path) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.status; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(status),UPDATE(status) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.skip_reason_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(skip_reason_code),UPDATE(skip_reason_code) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.updated_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(updated_at),UPDATE(updated_at) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.attempt_count; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(attempt_count) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.last_attempt_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(last_attempt_at) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_items.failure_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(failure_code) ON TABLE public.evm_sweep_items TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_reconciliation_cases; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;
GRANT SELECT ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_runtime;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.project_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(project_id) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.evm_sweep_leg_execution_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_leg_execution_id) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.signed_transaction_intent_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signed_transaction_intent_id) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.broadcast_attempt_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(broadcast_attempt_id) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.generation; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(generation) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.reason_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(reason_code) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.status; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(status),UPDATE(status) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.attempt_count; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(attempt_count),UPDATE(attempt_count) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.max_attempts; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(max_attempts) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.next_attempt_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(next_attempt_at),UPDATE(next_attempt_at) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.last_attempt_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(last_attempt_at),UPDATE(last_attempt_at) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.lease_owner; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(lease_owner),UPDATE(lease_owner) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.lease_acquired_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(lease_acquired_at),UPDATE(lease_acquired_at) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.lease_expires_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(lease_expires_at),UPDATE(lease_expires_at) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.lease_fencing_token; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(lease_fencing_token),UPDATE(lease_fencing_token) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.last_safe_error_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(last_safe_error_code),UPDATE(last_safe_error_code) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.last_error_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(last_error_at),UPDATE(last_error_at) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.safe_context; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(safe_context),UPDATE(safe_context) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.attention_reason_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(attention_reason_code),UPDATE(attention_reason_code) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.attention_requested_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(attention_requested_at),UPDATE(attention_requested_at) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.created_by; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_by) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.updated_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(updated_at),UPDATE(updated_at) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.resolution_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(resolution_code) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.resolution_actor_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(resolution_actor_id) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_reconciliation_cases.resolved_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(resolved_at) ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_sessions; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_sessions TO fiatless_runtime;
GRANT SELECT,INSERT ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.planning_cursor; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(planning_cursor) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.status; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(status) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.lease_owner; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(lease_owner) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.lease_acquired_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(lease_acquired_at) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.lease_expires_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(lease_expires_at) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.lease_fencing_token; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(lease_fencing_token) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.attempt_count; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(attempt_count) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.last_attempt_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(last_attempt_at) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.failure_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(failure_code) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.updated_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(updated_at) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.cancelled_by; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(cancelled_by) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.cancel_reason_code; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(cancel_reason_code) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.cancelled_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(cancelled_at) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_sessions.completed_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(completed_at) ON TABLE public.evm_sweep_sessions TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_signed_transaction_intents; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.evm_sweep_leg_execution_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_leg_execution_id) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.evm_sweep_nonce_allocation_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_nonce_allocation_id) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.evm_sweep_item_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_item_id) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.signing_generation; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signing_generation) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.execution_fencing_token; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(execution_fencing_token) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.protocol; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(protocol) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.protocol_identity; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(protocol_identity) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.tx_hash; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(tx_hash) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.signed_transaction_bytes; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signed_transaction_bytes) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.signed_transaction_sha256; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signed_transaction_sha256) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.serializer; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(serializer) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.signer_key_reference; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signer_key_reference) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.signer_key_version; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signer_key_version) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.signed_by; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signed_by) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.signed_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signed_at) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_signed_transaction_intents.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_sweep_writer;

--
-- Name: TABLE evm_sweep_transaction_links; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;
GRANT SELECT ON TABLE public.evm_sweep_transaction_links TO fiatless_runtime;

--
-- Name: COLUMN evm_sweep_transaction_links.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(id) ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_transaction_links.evm_sweep_leg_execution_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_leg_execution_id) ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_transaction_links.signed_transaction_intent_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signed_transaction_intent_id) ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_transaction_links.chain_transaction_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(chain_transaction_id) ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_transaction_links.project_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(project_id) ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_transaction_links.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_transaction_links.tx_hash; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(tx_hash) ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_transaction_links.source_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(source_address) ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_transaction_links.destination_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(destination_address) ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_transaction_links.linked_by; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(linked_by) ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_transaction_links.linked_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(linked_at) ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;

--
-- Name: COLUMN evm_sweep_transaction_links.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.evm_sweep_transaction_links TO fiatless_sweep_writer;

--
-- Name: TABLE history_backfill_job_assets; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.history_backfill_job_assets TO fiatless_runtime;

--
-- Name: TABLE history_backfill_jobs; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.history_backfill_jobs TO fiatless_runtime;

--
-- Name: TABLE idempotency_keys; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.idempotency_keys TO fiatless_runtime;

--
-- Name: TABLE outbound_broadcast_attempts; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.outbound_broadcast_attempts TO fiatless_runtime;

--
-- Name: TABLE outbound_canonical_reorg_account_fences; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.outbound_canonical_reorg_account_fences TO fiatless_runtime;

--
-- Name: TABLE outbound_canonical_reorg_cases; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.outbound_canonical_reorg_cases TO fiatless_runtime;
GRANT SELECT ON TABLE public.outbound_canonical_reorg_cases TO fiatless_admin;

--
-- Name: TABLE outbound_canonical_reorg_posting_links; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.outbound_canonical_reorg_posting_links TO fiatless_runtime;

--
-- Name: TABLE outbound_reconciliation_cases; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.outbound_reconciliation_cases TO fiatless_runtime;
GRANT SELECT ON TABLE public.outbound_reconciliation_cases TO fiatless_admin;

--
-- Name: TABLE outbox_events; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.outbox_events TO fiatless_runtime;

--
-- Name: TABLE project_asset_accounts; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.project_asset_accounts TO fiatless_runtime;
GRANT SELECT ON TABLE public.project_asset_accounts TO fiatless_sweep_writer;

--
-- Name: COLUMN project_asset_accounts.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(id) ON TABLE public.project_asset_accounts TO fiatless_sweep_writer;

--
-- Name: TABLE project_asset_postings; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.project_asset_postings TO fiatless_runtime;
GRANT SELECT ON TABLE public.project_asset_postings TO fiatless_sweep_writer;

--
-- Name: TABLE project_chain_transaction_roles; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.project_chain_transaction_roles TO fiatless_runtime;

--
-- Name: TABLE project_chain_transactions; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.project_chain_transactions TO fiatless_runtime;

--
-- Name: TABLE projects; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.projects TO fiatless_runtime;
GRANT SELECT ON TABLE public.projects TO fiatless_sweep_writer;

--
-- Name: COLUMN projects.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(id) ON TABLE public.projects TO fiatless_sweep_writer;

--
-- Name: TABLE signed_transaction_intents; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.signed_transaction_intents TO fiatless_runtime;

--
-- Name: TABLE solana_sweep_transaction_intents; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.solana_sweep_transaction_intents TO fiatless_runtime;
GRANT SELECT ON TABLE public.solana_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN solana_sweep_transaction_intents.signed_transaction_intent_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signed_transaction_intent_id) ON TABLE public.solana_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN solana_sweep_transaction_intents.evm_sweep_leg_execution_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_leg_execution_id) ON TABLE public.solana_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN solana_sweep_transaction_intents.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.solana_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN solana_sweep_transaction_intents.recent_blockhash; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(recent_blockhash) ON TABLE public.solana_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN solana_sweep_transaction_intents.last_valid_block_height; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(last_valid_block_height) ON TABLE public.solana_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN solana_sweep_transaction_intents.fee_payer_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_payer_address) ON TABLE public.solana_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN solana_sweep_transaction_intents.transaction_hash; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(transaction_hash) ON TABLE public.solana_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN solana_sweep_transaction_intents.maximum_fee_lamports; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(maximum_fee_lamports) ON TABLE public.solana_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN solana_sweep_transaction_intents.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.solana_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: TABLE solana_transaction_intents; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT ON TABLE public.solana_transaction_intents TO fiatless_runtime;

--
-- Name: TABLE sweeping_sessions; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.sweeping_sessions TO fiatless_runtime;
GRANT SELECT ON TABLE public.sweeping_sessions TO fiatless_admin;

--
-- Name: TABLE sweeps; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.sweeps TO fiatless_runtime;
GRANT SELECT ON TABLE public.sweeps TO fiatless_admin;

--
-- Name: TABLE task_health; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,UPDATE ON TABLE public.task_health TO fiatless_runtime;
GRANT SELECT ON TABLE public.task_health TO fiatless_admin;

--
-- Name: TABLE tokens; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.tokens TO fiatless_runtime;
GRANT SELECT ON TABLE public.tokens TO fiatless_admin;

--
-- Name: TABLE transactions; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.transactions TO fiatless_runtime;
GRANT SELECT ON TABLE public.transactions TO fiatless_admin;

--
-- Name: TABLE tron_sweep_transaction_intents; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.tron_sweep_transaction_intents TO fiatless_runtime;
GRANT SELECT ON TABLE public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN tron_sweep_transaction_intents.signed_transaction_intent_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signed_transaction_intent_id) ON TABLE public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN tron_sweep_transaction_intents.evm_sweep_leg_execution_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_leg_execution_id) ON TABLE public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN tron_sweep_transaction_intents.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN tron_sweep_transaction_intents.ref_block_number; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(ref_block_number) ON TABLE public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN tron_sweep_transaction_intents.ref_block_bytes; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(ref_block_bytes) ON TABLE public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN tron_sweep_transaction_intents.ref_block_hash; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(ref_block_hash) ON TABLE public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN tron_sweep_transaction_intents.transaction_timestamp; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(transaction_timestamp) ON TABLE public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN tron_sweep_transaction_intents.expiration; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(expiration) ON TABLE public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN tron_sweep_transaction_intents.transaction_hash; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(transaction_hash) ON TABLE public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN tron_sweep_transaction_intents.fee_limit_sun; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_limit_sun) ON TABLE public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN tron_sweep_transaction_intents.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: TABLE tron_transaction_intents; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT ON TABLE public.tron_transaction_intents TO fiatless_runtime;

--
-- Name: TABLE utxos; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.utxos TO fiatless_runtime;

--
-- Name: TABLE wallet_meta; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.wallet_meta TO fiatless_runtime;
GRANT SELECT ON TABLE public.wallet_meta TO fiatless_admin;
GRANT SELECT ON TABLE public.wallet_meta TO fiatless_sweep_writer;

--
-- Name: COLUMN wallet_meta.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(id) ON TABLE public.wallet_meta TO fiatless_sweep_writer;

--
-- Name: TABLE wallet_sync_cursors; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.wallet_sync_cursors TO fiatless_runtime;
GRANT SELECT ON TABLE public.wallet_sync_cursors TO fiatless_admin;

--
-- Name: TABLE wallets; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.wallets TO fiatless_runtime;
GRANT SELECT ON TABLE public.wallets TO fiatless_admin;
GRANT SELECT ON TABLE public.wallets TO fiatless_sweep_writer;

--
-- Name: COLUMN wallets.id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT UPDATE(id) ON TABLE public.wallets TO fiatless_sweep_writer;

--
-- Name: TABLE webhook_deliveries; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,UPDATE ON TABLE public.webhook_deliveries TO fiatless_runtime;

--
-- Name: TABLE webhook_endpoints; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,UPDATE ON TABLE public.webhook_endpoints TO fiatless_runtime;

--
-- Name: TABLE xrpl_account_reserves; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,UPDATE ON TABLE public.xrpl_account_reserves TO fiatless_runtime;

--
-- Name: TABLE xrpl_supported_issuers; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.xrpl_supported_issuers TO fiatless_runtime;

--
-- Name: TABLE xrpl_sweep_account_reserves; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.xrpl_sweep_account_reserves TO fiatless_runtime;
GRANT SELECT ON TABLE public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_account_reserves.balance_observation_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(balance_observation_id) ON TABLE public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_account_reserves.evm_sweep_item_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_item_id) ON TABLE public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_account_reserves.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_account_reserves.account_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(account_address) ON TABLE public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_account_reserves.xrp_balance_drops; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(xrp_balance_drops) ON TABLE public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_account_reserves.owner_count; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(owner_count) ON TABLE public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_account_reserves.reserve_base_drops; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(reserve_base_drops) ON TABLE public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_account_reserves.reserve_increment_drops; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(reserve_increment_drops) ON TABLE public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_account_reserves.observed_ledger; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(observed_ledger) ON TABLE public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_account_reserves.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;

--
-- Name: TABLE xrpl_sweep_transaction_intents; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_runtime;
GRANT SELECT ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_transaction_intents.signed_transaction_intent_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signed_transaction_intent_id) ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_transaction_intents.evm_sweep_leg_execution_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(evm_sweep_leg_execution_id) ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_transaction_intents.blockchain_id; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(blockchain_id) ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_transaction_intents.source_address; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(source_address) ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_transaction_intents.account_sequence; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(account_sequence) ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_transaction_intents.signed_at_ledger; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(signed_at_ledger) ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_transaction_intents.last_ledger_sequence; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(last_ledger_sequence) ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_transaction_intents.fee_drops; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(fee_drops) ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_transaction_intents.transaction_hash; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(transaction_hash) ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: COLUMN xrpl_sweep_transaction_intents.created_at; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT INSERT(created_at) ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;

--
-- Name: TABLE xrpl_transaction_intents; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT ON TABLE public.xrpl_transaction_intents TO fiatless_runtime;

--
-- Name: TABLE xrpl_trust_lines; Type: ACL; Schema: public; Owner: fiatless_schema_owner
--

GRANT SELECT,INSERT,UPDATE ON TABLE public.xrpl_trust_lines TO fiatless_runtime;

--
-- Name: DEFAULT PRIVILEGES FOR TYPES; Type: DEFAULT ACL; Schema: -; Owner: fiatless_schema_owner
--

ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner REVOKE ALL ON TYPES FROM PUBLIC;

--
-- Name: DEFAULT PRIVILEGES FOR FUNCTIONS; Type: DEFAULT ACL; Schema: -; Owner: fiatless_schema_owner
--

ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner REVOKE ALL ON FUNCTIONS FROM PUBLIC;


--
-- PostgreSQL database dump complete
--

-- V1 is deliberately single-tenant. The deterministic project makes bootstrap
-- API keys project-scoped without hiding an implicit tenant in application code.
-- The metadata marker lets the rollback remove only a row this migration created,
-- and only while it remains unreferenced.
INSERT INTO projects (id, slug, name, status, metadata)
VALUES (
    '00000000-0000-0000-0000-000000000001',
    'default',
    'Default project',
    'active',
    '{"provisioned_by":"migration:8_functions_triggers_views_constraints_grants"}'::jsonb
)
ON CONFLICT (id) DO NOTHING;


COMMIT;
