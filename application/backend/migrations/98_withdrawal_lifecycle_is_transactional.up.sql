BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 98 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 98 — a withdrawal lifecycle event is written by the transition.
--
-- # What was missing
--
-- The merchant contract promises an event for every withdrawal lifecycle state.
-- What existed was one Go call per chain per state, and only two chains had
-- written them: EVM (broadcast, confirming, confirmed, failed) and Solana
-- (confirmed, failed). Tron, Bitcoin and XRPL settled in silence, and so did
-- every attempts-exhausted transition on every chain — including the reaper,
-- which closes a customer's withdrawal and told nobody.
--
-- Counting the writers is the argument for putting this in the database.
-- `withdrawals.status` is written from roughly forty statements across nine
-- packages; a lane that forgets its append is indistinguishable from a lane
-- with nothing to report, and nothing fails when it forgets. A trigger on the
-- table cannot be forgotten: it fires for the statement that made the
-- transition, in that statement's transaction, whichever package, worker,
-- recovery path, CLI or psql session issued it. Adding a chain adds nothing
-- here.
--
-- # Why the trigger is DEFERRABLE INITIALLY DEFERRED
--
-- Two chains already write some of these events from Go, with the same
-- deduplication keys, and their inserts require RowsAffected = 1. An immediate
-- trigger would insert first and turn every one of those into a unique
-- violation — that is, it would break settlement on the lanes that already
-- work. Deferred, the trigger runs at COMMIT, after the Go writer, and its
-- ON CONFLICT DO NOTHING makes it a no-op wherever a lane already spoke. It is
-- still the same transaction: an event cannot survive a rolled-back transition,
-- and a committed transition cannot lack its event.
--
-- The event is therefore emitted exactly once per (withdrawal, event type), by
-- whichever writer got there first, and the remaining Go writers can be deleted
-- one lane at a time without a flag day.
--
-- # Amount and asset
--
-- Terminal events carry `amounts`, the same shape the deposit-side
-- `transaction.confirmed` payload uses: an array of {chain_asset_id, amount}
-- with the exact stored string. A withdrawal has exactly one asset and one
-- principal, so the array has one element — the shape is shared so an
-- integrator parses one thing, not two.

CREATE FUNCTION public.append_withdrawal_lifecycle_event()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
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

CREATE CONSTRAINT TRIGGER withdrawals_lifecycle_outbox
AFTER INSERT OR UPDATE ON public.withdrawals
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION public.append_withdrawal_lifecycle_event();

COMMENT ON FUNCTION public.append_withdrawal_lifecycle_event() IS
    'Appends one outbox event per withdrawal status transition, in the transaction that made it. Deferred so a lane that still writes its own event wins the deduplication key.';

COMMIT;
