-- Rule: a broadcast attempt is never deleted, keeps its identity, moves only along its lifecycle and ends
--   immutable.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_outbound_broadcast_attempt.
-- Without it: the record of which signed bytes reached a node could be lost or rewritten.
CREATE TRIGGER outbound_broadcast_attempts_identity_guard BEFORE DELETE OR UPDATE ON public.outbound_broadcast_attempts FOR EACH ROW EXECUTE FUNCTION public.protect_outbound_broadcast_attempt();
COMMENT ON TRIGGER outbound_broadcast_attempts_identity_guard ON public.outbound_broadcast_attempts IS
    'Rule: a broadcast attempt is never deleted, keeps its identity, moves only along its lifecycle and ends '
    'immutable. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running '
    'protect_outbound_broadcast_attempt. Without it: the record of which signed bytes reached a node could be lost '
    'or rewritten.';
