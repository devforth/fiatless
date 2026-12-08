-- Rule: a Bitcoin sweep broadcast attempt opens only by the run's live claim, over an intent of its run with its
--   exact signed bytes.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_new_bitcoin_sweep_broadcast_attempt.
-- Without it: a send could be recorded that nothing could reproduce, or by a worker that lost its claim.
CREATE TRIGGER bitcoin_sweep_broadcast_attempts_insert_guard BEFORE INSERT ON public.bitcoin_sweep_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt();
COMMENT ON TRIGGER bitcoin_sweep_broadcast_attempts_insert_guard ON public.bitcoin_sweep_broadcast_attempts IS
    'Rule: a Bitcoin sweep broadcast attempt opens only by the run''s live claim, over an intent of its run with '
    'its exact signed bytes. Mechanism: row lock: BEFORE INSERT row trigger running '
    'validate_new_bitcoin_sweep_broadcast_attempt. Without it: a send could be recorded that nothing could '
    'reproduce, or by a worker that lost its claim.';
