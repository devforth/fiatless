BEGIN;

-- Never silently discard durable evidence that may still fence funds.
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM outbound_canonical_reorg_cases) THEN
        RAISE EXCEPTION 'cannot downgrade migration 14 with canonical reorg evidence'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

DROP TRIGGER IF EXISTS project_asset_accounts_canonical_reorg_fence_guard
    ON project_asset_accounts;
DROP TRIGGER IF EXISTS outbound_canonical_reorg_cases_fence_guard
    ON outbound_canonical_reorg_cases;
DROP TRIGGER IF EXISTS outbound_canonical_reorg_posting_links_append_only
    ON outbound_canonical_reorg_posting_links;
DROP TRIGGER IF EXISTS outbound_canonical_reorg_account_fences_append_only
    ON outbound_canonical_reorg_account_fences;
DROP TRIGGER IF EXISTS outbound_canonical_reorg_posting_links_insert_guard
    ON outbound_canonical_reorg_posting_links;
DROP TRIGGER IF EXISTS outbound_canonical_reorg_account_fences_insert_guard
    ON outbound_canonical_reorg_account_fences;
DROP TRIGGER IF EXISTS outbound_canonical_reorg_cases_identity_guard
    ON outbound_canonical_reorg_cases;
DROP TRIGGER IF EXISTS outbound_canonical_reorg_cases_insert_guard
    ON outbound_canonical_reorg_cases;

DROP FUNCTION IF EXISTS validate_outbound_canonical_reorg_case_fences();
DROP FUNCTION IF EXISTS validate_outbound_canonical_reorg_account_state();
DROP FUNCTION IF EXISTS reject_outbound_canonical_reorg_link_mutation();
DROP FUNCTION IF EXISTS validate_new_outbound_canonical_reorg_posting_link();
DROP FUNCTION IF EXISTS validate_new_outbound_canonical_reorg_account_fence();
DROP FUNCTION IF EXISTS protect_outbound_canonical_reorg_case();
DROP FUNCTION IF EXISTS validate_new_outbound_canonical_reorg_case();

DROP TABLE IF EXISTS outbound_canonical_reorg_posting_links;
DROP TABLE IF EXISTS outbound_canonical_reorg_account_fences;
DROP TABLE IF EXISTS outbound_canonical_reorg_cases;

COMMIT;
