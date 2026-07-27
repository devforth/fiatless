BEGIN;

-- Restore the migration-8 account lifecycle. Existing closed rows remain
-- protected by protect_project_asset_account(). V1 has no application account-
-- closure writer, so this is reversible only as a controlled deployment
-- rollback: stop all money/scanner workers first and prohibit direct status
-- updates for the entire interval after this guard is removed. A later release
-- that adds any closure caller must replace this down migration with a durable
-- drain/reorg-safety protocol before downgrade is permitted.
--
-- Take the lock before removing the trigger so an in-flight manual status
-- update cannot cross the precondition boundary unnoticed.
LOCK TABLE project_asset_accounts IN ACCESS EXCLUSIVE MODE;

DROP TRIGGER IF EXISTS project_asset_accounts_closure_disabled_v1
    ON project_asset_accounts;
DROP FUNCTION IF EXISTS reject_project_asset_account_closure_v1();

COMMIT;
