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

-- The USD reference rate of each asset a transaction moved, read once its confirmation committed; informational only,
-- absent where no fresh rate existed then, and replaced at each confirmation.
CREATE TABLE public.transaction_usd_rates (
    chain_transaction_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    usd_rate numeric NOT NULL,
    CONSTRAINT transaction_usd_rates_positive CHECK (usd_rate > 0),
    PRIMARY KEY (chain_transaction_id, chain_asset_id)
);
GRANT SELECT, INSERT, DELETE ON public.transaction_usd_rates TO fiatless_runtime;

-- Transaction events go to payments alone: a payout's status move has no announcement left to queue.
DROP TRIGGER withdrawals_queue_late_work ON public.withdrawals;
DROP FUNCTION public.queue_late_work_of_payout();

-- No writer ever wrote the role 'manual'.
ALTER TABLE public.project_chain_transaction_roles
    DROP CONSTRAINT project_chain_transaction_roles_role_check,
    ADD CONSTRAINT project_chain_transaction_roles_role_check CHECK (role IN ('deposit', 'withdrawal', 'sweep'));

COMMIT;
