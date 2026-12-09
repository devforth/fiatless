-- Rule: a ledger account is never deleted, keeps its identity, and changes status only along its lifecycle,
--   advancing lock_version exactly once.
-- Mechanism: re-check only, before the update or delete.
-- Without it: a frozen account could be thawed by a stale writer, or its postings lose their account.
CREATE OR REPLACE FUNCTION public.protect_ledger_account() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'ledger accounts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'ledger account identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'active' AND NEW.status = 'frozen') OR
        (OLD.status = 'frozen' AND NEW.status = 'active')
    ) THEN
        RAISE EXCEPTION 'invalid ledger account status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status THEN
        IF NEW.lock_version <> OLD.lock_version + 1 THEN
            RAISE EXCEPTION 'ledger account status transition must increment lock_version exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lock_version IS DISTINCT FROM OLD.lock_version THEN
        RAISE EXCEPTION 'ledger account lock_version may change only with status'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_ledger_account() IS
    'Rule: a ledger account is never deleted, keeps its identity, and changes status only along its lifecycle, '
    'advancing lock_version exactly once. Mechanism: re-check only, before the update or delete. Without it: a '
    'frozen account could be thawed by a stale writer, or its postings lose their account.';

REVOKE ALL ON FUNCTION public.protect_ledger_account() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_ledger_account() TO fiatless_runtime;

-- Rule: a ledger account is never deleted, keeps its identity, and changes status only along its lifecycle,
--   advancing lock_version exactly once.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_ledger_account.
-- Without it: a frozen account could be thawed by a stale writer, or its postings lose their account.
CREATE OR REPLACE TRIGGER ledger_accounts_identity_guard BEFORE DELETE OR UPDATE ON public.ledger_accounts FOR EACH ROW EXECUTE FUNCTION public.protect_ledger_account();
COMMENT ON TRIGGER ledger_accounts_identity_guard ON public.ledger_accounts IS
    'Rule: a ledger account is never deleted, keeps its identity, and changes status only along its lifecycle, '
    'advancing lock_version exactly once. Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running '
    'protect_ledger_account. Without it: a frozen account could be thawed by a stale writer, or its postings lose '
    'their account.';
