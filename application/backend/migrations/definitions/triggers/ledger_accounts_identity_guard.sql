-- Rule: a ledger account is never deleted, keeps its identity, and changes status only along its lifecycle,
--   advancing lock_version exactly once.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_ledger_account.
-- Without it: a frozen account could be thawed by a stale writer, or its postings lose their account.
CREATE TRIGGER ledger_accounts_identity_guard BEFORE DELETE OR UPDATE ON public.ledger_accounts FOR EACH ROW EXECUTE FUNCTION public.protect_ledger_account();
COMMENT ON TRIGGER ledger_accounts_identity_guard ON public.ledger_accounts IS
    'Rule: a ledger account is never deleted, keeps its identity, and changes status only along its lifecycle, '
    'advancing lock_version exactly once. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running '
    'protect_ledger_account. Without it: a frozen account could be thawed by a stale writer, or its postings lose '
    'their account.';
