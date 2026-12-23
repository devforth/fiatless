BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 218 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- A page of GET /api/v1/transactions, newest first: without it every page sorts the whole table.
CREATE INDEX idx_chain_transactions_listing ON public.chain_transactions (created_at DESC, id DESC);

COMMIT;
