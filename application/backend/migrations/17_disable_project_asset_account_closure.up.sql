BEGIN;

-- V1 project asset accounts remain durable ledger identities for the lifetime
-- of their on-chain history. A currently zero balance does not make an account
-- safe to close: a later canonical reorg or same-hash reappearance may still
-- need to append an exact posting. Keep active <-> frozen available for money
-- controls, but reject every new transition into the terminal closed state.
CREATE FUNCTION reject_project_asset_account_closure_v1()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.status = 'closed' AND (TG_OP = 'INSERT' OR OLD.status <> 'closed') THEN
        RAISE EXCEPTION 'project asset account closure is disabled in v1'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER project_asset_accounts_closure_disabled_v1
BEFORE INSERT OR UPDATE ON project_asset_accounts
FOR EACH ROW
EXECUTE FUNCTION reject_project_asset_account_closure_v1();

COMMENT ON FUNCTION reject_project_asset_account_closure_v1() IS
    'V1 reorg safety: durable project asset ledger accounts may be frozen and reopened, but may not newly enter the terminal closed state.';

COMMIT;
