BEGIN;

-- Intentionally irreversible: a rollback must never silently re-enable money
-- movement. Operators may activate a future durable sweep capability only via
-- its audited asset-state workflow.
DO $$
BEGIN
    NULL;
END;
$$;

COMMIT;
