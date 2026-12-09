-- Rule: a payout reference retired by a network's start-over is never used again.
-- Mechanism: re-check only, before the insert, raising the constraint name uq_withdrawals_external_id.
-- Without it: a merchant retry after a start-over could create a second payout for one reference.
CREATE OR REPLACE FUNCTION public.validate_new_withdrawal_reference() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.retired_payout_references WHERE external_id = NEW.external_id) THEN
        -- The reference's own constraint: the api answers it as the conflict it is.
        RAISE EXCEPTION 'external_id % named a payout of a network that started over', NEW.external_id
            USING ERRCODE = '23505', CONSTRAINT = 'uq_withdrawals_external_id';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_withdrawal_reference() IS
    'Rule: a payout reference retired by a network''s start-over is never used again. Mechanism: re-check only, '
    'before the insert, raising the constraint name uq_withdrawals_external_id. Without it: a merchant retry after '
    'a start-over could create a second payout for one reference.';

REVOKE ALL ON FUNCTION public.validate_new_withdrawal_reference() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_withdrawal_reference() TO fiatless_runtime;

-- Rule: a payout reference retired by a network's start-over is never used again.
-- Mechanism: re-check only: BEFORE INSERT row trigger, when ((new.external_id IS NOT NULL)), running
--   validate_new_withdrawal_reference.
-- Without it: a merchant retry after a start-over could create a second payout for one reference.
CREATE OR REPLACE TRIGGER withdrawals_refuse_retired_reference BEFORE INSERT ON public.withdrawals FOR EACH ROW WHEN ((new.external_id IS NOT NULL)) EXECUTE FUNCTION public.validate_new_withdrawal_reference();
COMMENT ON TRIGGER withdrawals_refuse_retired_reference ON public.withdrawals IS
    'Rule: a payout reference retired by a network''s start-over is never used again. Mechanism: re-check only: '
    'BEFORE INSERT row trigger, when ((new.external_id IS NOT NULL)), running validate_new_withdrawal_reference. '
    'Without it: a merchant retry after a start-over could create a second payout for one reference.';
