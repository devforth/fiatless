-- Rule: a nonce gap fill takes only a nonce the gateway never signed below a waiting payout, changes only its
--   status (never its signed bytes) and is never deleted.
-- Mechanism: re-check only: BEFORE INSERT or DELETE or UPDATE row trigger running guard_evm_nonce_gap_fill.
-- Without it: a gap fill could spend a payout's nonce, or its signed bytes change after signing.
CREATE TRIGGER evm_nonce_gap_fills_guard BEFORE INSERT OR DELETE OR UPDATE ON public.evm_nonce_gap_fills FOR EACH ROW EXECUTE FUNCTION public.guard_evm_nonce_gap_fill();
COMMENT ON TRIGGER evm_nonce_gap_fills_guard ON public.evm_nonce_gap_fills IS
    'Rule: a nonce gap fill takes only a nonce the gateway never signed below a waiting payout, changes only its '
    'status (never its signed bytes) and is never deleted. Mechanism: re-check only: BEFORE INSERT or DELETE or '
    'UPDATE row trigger running guard_evm_nonce_gap_fill. Without it: a gap fill could spend a payout''s nonce, or '
    'its signed bytes change after signing.';
