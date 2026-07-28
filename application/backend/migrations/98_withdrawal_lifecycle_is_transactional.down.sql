BEGIN;
SET LOCAL search_path = pg_catalog, public;

DROP TRIGGER IF EXISTS withdrawals_lifecycle_outbox ON public.withdrawals;
DROP FUNCTION IF EXISTS public.append_withdrawal_lifecycle_event();

COMMIT;
