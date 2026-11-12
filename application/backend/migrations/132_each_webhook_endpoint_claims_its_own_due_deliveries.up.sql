BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- One endpoint's due deliveries by index, so a backlog at another endpoint is never walked to claim them.
CREATE INDEX idx_webhook_deliveries_endpoint_ready
    ON public.webhook_deliveries (webhook_endpoint_id, next_attempt_at, created_at, id)
    WHERE status = 'pending';

-- Nothing claims across endpoints now, and statistics taken before a burst walked this one past every other
-- endpoint's backlog.
DROP INDEX public.idx_webhook_deliveries_ready;

COMMIT;
