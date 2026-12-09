-- Rule: a posting's account belongs to its network and asset, its amount is exact in the asset's decimals, and
--   postings to one account are written one at a time.
-- Mechanism: row lock on the ledger account, before the posting is inserted.
-- Without it: two postings could each pass the balance check alone and together overdraw the account.
CREATE OR REPLACE FUNCTION public.lock_ledger_posting_account() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    PERFORM 1
      FROM public.ledger_accounts
     WHERE id = NEW.ledger_account_id
       AND blockchain_id = NEW.blockchain_id
       AND chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'posting account identity does not match network/asset'
            USING ERRCODE = '23503';
    END IF;
    PERFORM public.validate_outbound_exact_asset_amount(
        NEW.chain_asset_id, NEW.blockchain_id, NEW.amount
    );
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.lock_ledger_posting_account() IS
    'Rule: a posting''s account belongs to its network and asset, its amount is exact in the asset''s decimals, and'
    ' postings to one account are written one at a time. Mechanism: row lock on the ledger account, before the '
    'posting is inserted. Without it: two postings could each pass the balance check alone and together overdraw '
    'the account.';

REVOKE ALL ON FUNCTION public.lock_ledger_posting_account() FROM PUBLIC;
GRANT ALL ON FUNCTION public.lock_ledger_posting_account() TO fiatless_runtime;

-- Rule: a posting's account belongs to its network and asset, its amount is exact in the asset's decimals, and
--   postings to one account are written one at a time.
-- Mechanism: row lock: BEFORE INSERT row trigger running lock_ledger_posting_account.
-- Without it: two postings could each pass the balance check alone and together overdraw the account.
CREATE OR REPLACE TRIGGER ledger_postings_lock_account BEFORE INSERT ON public.ledger_postings FOR EACH ROW EXECUTE FUNCTION public.lock_ledger_posting_account();
COMMENT ON TRIGGER ledger_postings_lock_account ON public.ledger_postings IS
    'Rule: a posting''s account belongs to its network and asset, its amount is exact in the asset''s decimals, and'
    ' postings to one account are written one at a time. Mechanism: row lock: BEFORE INSERT row trigger running '
    'lock_ledger_posting_account. Without it: two postings could each pass the balance check alone and together '
    'overdraw the account.';
