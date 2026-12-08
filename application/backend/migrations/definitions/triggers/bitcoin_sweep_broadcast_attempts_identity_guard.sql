-- Rule: a Bitcoin sweep broadcast attempt is never deleted, keeps its identity and moves only along its lifecycle.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_bitcoin_sweep_broadcast_attempt.
-- Without it: the record of which consolidation bytes reached a node could be lost or rewritten.
CREATE TRIGGER bitcoin_sweep_broadcast_attempts_identity_guard BEFORE DELETE OR UPDATE ON public.bitcoin_sweep_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.protect_bitcoin_sweep_broadcast_attempt();
COMMENT ON TRIGGER bitcoin_sweep_broadcast_attempts_identity_guard ON public.bitcoin_sweep_broadcast_attempts IS
    'Rule: a Bitcoin sweep broadcast attempt is never deleted, keeps its identity and moves only along its '
    'lifecycle. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running '
    'protect_bitcoin_sweep_broadcast_attempt. Without it: the record of which consolidation bytes reached a node '
    'could be lost or rewritten.';
