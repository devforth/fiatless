-- Rule: an idempotency claim keeps its identity, and its terminal response never changes.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_idempotency_key_identity.
-- Without it: a retried request could get a different answer from the first.
CREATE TRIGGER idempotency_keys_identity_immutable BEFORE UPDATE ON public.idempotency_keys FOR EACH ROW EXECUTE FUNCTION public.protect_idempotency_key_identity();
COMMENT ON TRIGGER idempotency_keys_identity_immutable ON public.idempotency_keys IS
    'Rule: an idempotency claim keeps its identity, and its terminal response never changes. Mechanism: re-check '
    'only: BEFORE UPDATE row trigger running protect_idempotency_key_identity. Without it: a retried request could '
    'get a different answer from the first.';
