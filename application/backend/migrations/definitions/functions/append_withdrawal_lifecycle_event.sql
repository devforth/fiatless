-- Rule: every status a merchant payout reaches, but signing, is announced once, in the transaction that wrote it.
-- Mechanism: kept total, deferred to commit: inserts the outbox event, deduplicated by payout and status.
-- Without it: a payout could change status with no webhook, or announce one status twice.
CREATE OR REPLACE FUNCTION public.append_withdrawal_lifecycle_event() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    -- An internal move is no merchant's, so it announces nothing.
    IF NEW.kind <> 'payout' OR (TG_OP = 'UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status) OR
       NEW.status = 'signing' THEN
        RETURN NULL;
    END IF;

    -- The key names the status in its older spelling, so a status announced before keeps stopping a repeat.
    INSERT INTO public.outbox_events (
        id, deduplication_key, event_type, aggregate_type,
        aggregate_id, payload, occurred_at, created_at
    ) VALUES (
        gen_random_uuid(),
        'withdrawal:' || NEW.id::text || ':withdrawal.' || NEW.status,
        'payout.' || NEW.status,
        'withdrawal',
        NEW.id::text,
        public.withdrawal_event_payload(NEW),
        NEW.updated_at,
        clock_timestamp()
    )
    ON CONFLICT (deduplication_key) DO NOTHING;

    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.append_withdrawal_lifecycle_event() IS
    'Rule: every status a merchant payout reaches, but signing, is announced once, in the transaction that wrote '
    'it. Mechanism: kept total, deferred to commit: inserts the outbox event, deduplicated by payout and status. '
    'Without it: a payout could change status with no webhook, or announce one status twice.';

REVOKE ALL ON FUNCTION public.append_withdrawal_lifecycle_event() FROM PUBLIC;

-- Rule: every status a merchant payout reaches, but signing, is announced once, in the transaction that wrote it.
-- Mechanism: kept total: AFTER INSERT or UPDATE row trigger, deferred to commit, running
--   append_withdrawal_lifecycle_event.
-- Without it: a payout could change status with no webhook, or announce one status twice.
DROP TRIGGER IF EXISTS withdrawals_lifecycle_outbox ON public.withdrawals;
CREATE CONSTRAINT TRIGGER withdrawals_lifecycle_outbox AFTER INSERT OR UPDATE ON public.withdrawals DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.append_withdrawal_lifecycle_event();
COMMENT ON TRIGGER withdrawals_lifecycle_outbox ON public.withdrawals IS
    'Rule: every status a merchant payout reaches, but signing, is announced once, in the transaction that wrote '
    'it. Mechanism: kept total: AFTER INSERT or UPDATE row trigger, deferred to commit, running '
    'append_withdrawal_lifecycle_event. Without it: a payout could change status with no webhook, or announce one '
    'status twice.';
