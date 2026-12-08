-- Rule: a sweep leaves an active deposit wallet of its network for the bound treasury, waiting only on a top-up of
--   its own address; a gas top-up sends the native asset to an active deposit wallet.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_withdrawal_kind.
-- Without it: a sweep could empty an address into anything but the treasury.
CREATE TRIGGER withdrawals_kind_guard BEFORE INSERT ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_kind();
COMMENT ON TRIGGER withdrawals_kind_guard ON public.withdrawals IS
    'Rule: a sweep leaves an active deposit wallet of its network for the bound treasury, waiting only on a top-up '
    'of its own address; a gas top-up sends the native asset to an active deposit wallet. Mechanism: re-check only:'
    ' BEFORE INSERT row trigger running validate_withdrawal_kind. Without it: a sweep could empty an address into '
    'anything but the treasury.';
