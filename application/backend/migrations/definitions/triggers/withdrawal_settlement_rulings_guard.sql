-- Rule: a settlement ruling names a refused payout's own landed transaction and its audit event, and decides only a
--   short or unclear transfer.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_withdrawal_settlement_ruling.
-- Without it: an operator ruling could settle a payout the chain already settles, or on another payout's
--   transaction.
CREATE TRIGGER withdrawal_settlement_rulings_guard BEFORE INSERT ON public.withdrawal_settlement_rulings FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_settlement_ruling();
COMMENT ON TRIGGER withdrawal_settlement_rulings_guard ON public.withdrawal_settlement_rulings IS
    'Rule: a settlement ruling names a refused payout''s own landed transaction and its audit event, and decides '
    'only a short or unclear transfer. Mechanism: re-check only: BEFORE INSERT row trigger running '
    'validate_withdrawal_settlement_ruling. Without it: an operator ruling could settle a payout the chain already '
    'settles, or on another payout''s transaction.';
