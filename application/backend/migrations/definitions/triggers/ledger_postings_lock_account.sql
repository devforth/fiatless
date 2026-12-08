-- Rule: a posting's account belongs to its network and asset, its amount is exact in the asset's decimals, and
--   postings to one account are written one at a time.
-- Mechanism: row lock: BEFORE INSERT row trigger running lock_ledger_posting_account.
-- Without it: two postings could each pass the balance check alone and together overdraw the account.
CREATE TRIGGER ledger_postings_lock_account BEFORE INSERT ON public.ledger_postings FOR EACH ROW EXECUTE FUNCTION public.lock_ledger_posting_account();
COMMENT ON TRIGGER ledger_postings_lock_account ON public.ledger_postings IS
    'Rule: a posting''s account belongs to its network and asset, its amount is exact in the asset''s decimals, and'
    ' postings to one account are written one at a time. Mechanism: row lock: BEFORE INSERT row trigger running '
    'lock_ledger_posting_account. Without it: two postings could each pass the balance check alone and together '
    'overdraw the account.';
