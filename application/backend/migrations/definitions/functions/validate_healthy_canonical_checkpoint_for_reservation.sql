-- Rule: a payout hold is taken only while its network's canonical checkpoint admits a spend: missing, ambiguous,
--   stale, halted, failing or lagging checkpoints admit none.
-- Mechanism: row lock (key share) on the checkpoint, before the hold is inserted.
-- Without it: money could leave while the scanner is blind to a reorg or a double spend.
CREATE OR REPLACE FUNCTION public.validate_healthy_canonical_checkpoint_for_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    PERFORM 1
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id
       AND withdrawal.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal reservation has no matching network identity'
            USING ERRCODE = '23503';
    END IF;

    PERFORM 1
       FROM public.chain_sync_checkpoints AS checkpoint
      WHERE checkpoint.blockchain_id = NEW.blockchain_id
        AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
      FOR KEY SHARE;
    IF public.canonical_checkpoint_admits_spend(NEW.blockchain_id) IS NOT TRUE THEN
        RAISE EXCEPTION
            'canonical checkpoint is unavailable for withdrawal reservation'
            USING ERRCODE = '55000', CONSTRAINT = 'reservation_needs_healthy_checkpoint';
    END IF;

    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_healthy_canonical_checkpoint_for_reservation() IS
    'Rule: a payout hold is taken only while its network''s canonical checkpoint admits a spend: missing, '
    'ambiguous, stale, halted, failing or lagging checkpoints admit none. Mechanism: row lock (key share) on the '
    'checkpoint, before the hold is inserted. Without it: money could leave while the scanner is blind to a reorg '
    'or a double spend.';

REVOKE ALL ON FUNCTION public.validate_healthy_canonical_checkpoint_for_reservation() FROM PUBLIC;

-- Rule: a payout hold is taken only while its network's canonical checkpoint admits a spend: missing, ambiguous,
--   stale, halted, failing or lagging checkpoints admit none.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_healthy_canonical_checkpoint_for_reservation.
-- Without it: money could leave while the scanner is blind to a reorg or a double spend.
CREATE OR REPLACE TRIGGER withdrawal_reservations_canonical_checkpoint_guard BEFORE INSERT ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.validate_healthy_canonical_checkpoint_for_reservation();
COMMENT ON TRIGGER withdrawal_reservations_canonical_checkpoint_guard ON public.withdrawal_reservations IS
    'Rule: a payout hold is taken only while its network''s canonical checkpoint admits a spend: missing, '
    'ambiguous, stale, halted, failing or lagging checkpoints admit none. Mechanism: row lock: BEFORE INSERT row '
    'trigger running validate_healthy_canonical_checkpoint_for_reservation. Without it: money could leave while the'
    ' scanner is blind to a reorg or a double spend.';
