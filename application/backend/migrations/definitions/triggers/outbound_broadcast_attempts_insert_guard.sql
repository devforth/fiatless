-- Rule: a broadcast attempt is opened only by the live claim that signed its intent, or the reconciliation claim
--   that runs it, under the intent's fence.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_new_outbound_broadcast_attempt.
-- Without it: a worker that lost its lease could send bytes another worker owns.
CREATE TRIGGER outbound_broadcast_attempts_insert_guard BEFORE INSERT ON public.outbound_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_broadcast_attempt();
COMMENT ON TRIGGER outbound_broadcast_attempts_insert_guard ON public.outbound_broadcast_attempts IS
    'Rule: a broadcast attempt is opened only by the live claim that signed its intent, or the reconciliation claim'
    ' that runs it, under the intent''s fence. Mechanism: row lock: BEFORE INSERT row trigger running '
    'validate_new_outbound_broadcast_attempt. Without it: a worker that lost its lease could send bytes another '
    'worker owns.';
