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

-- Writers wait until the sums below are taken: a posting between the sum and the trigger would be counted by neither.
LOCK TABLE public.project_asset_accounts, public.project_asset_postings IN SHARE ROW EXCLUSIVE MODE;

-- Each account's posted total, kept by the statement that posts: the payout gates read it by key, not every posting
-- once per queued payout. The reservation guards still sum the postings themselves.
CREATE TABLE public.project_asset_account_balances (
    project_asset_account_id uuid PRIMARY KEY
        REFERENCES public.project_asset_accounts (id) ON DELETE RESTRICT,
    posted numeric NOT NULL
);

-- One row per account a statement posted to, in account order so concurrent writers lock in one order.
CREATE FUNCTION public.post_project_asset_account_balances()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    INSERT INTO public.project_asset_account_balances AS balance (project_asset_account_id, posted)
    SELECT inserted.project_asset_account_id,
           sum(CASE inserted.direction WHEN 'credit' THEN inserted.amount ELSE -inserted.amount END)
      FROM inserted
     GROUP BY inserted.project_asset_account_id
     ORDER BY 1
    ON CONFLICT (project_asset_account_id) DO UPDATE SET posted = balance.posted + EXCLUDED.posted;
    RETURN NULL;
END;
$function$;

-- Only that trigger writes a balance: any other write would part it from its postings.
CREATE FUNCTION public.reject_direct_project_asset_account_balance_write()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    IF TG_OP = 'DELETE' OR pg_trigger_depth() < 2 THEN
        RAISE EXCEPTION 'a project asset account balance is written only by the postings it sums'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$function$;

INSERT INTO public.project_asset_account_balances (project_asset_account_id, posted)
SELECT posting.project_asset_account_id,
       sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END)
  FROM public.project_asset_postings AS posting
 GROUP BY posting.project_asset_account_id;

CREATE TRIGGER project_asset_postings_balance
    AFTER INSERT ON public.project_asset_postings REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.post_project_asset_account_balances();
CREATE TRIGGER project_asset_account_balances_follow_postings
    BEFORE INSERT OR UPDATE OR DELETE ON public.project_asset_account_balances
    FOR EACH ROW EXECUTE FUNCTION public.reject_direct_project_asset_account_balance_write();

GRANT SELECT, INSERT, UPDATE, DELETE ON public.project_asset_account_balances TO fiatless_runtime;

-- The treasury's ledger without the deposits posted to the same account: its payouts and adjustments.
CREATE INDEX idx_project_asset_postings_treasury_roots
    ON public.project_asset_postings (blockchain_id, chain_asset_id)
    WHERE source_type <> 'chain_effect' AND reverses_posting_id IS NULL;

-- What moved since a custody reading: the blocks above it, not the network's every event.
-- Partial, so a foreign key's lookup by (id, network) never reads the network through it.
CREATE INDEX idx_chain_events_position ON public.chain_events (blockchain_id, block_position)
    WHERE block_position IS NOT NULL;

-- An address's coins largest first, as selection takes them, so the gate reads the treasury's best 200 under any dust:
-- the index it replaces made a young network's statistics read every coin there and sort them.
DROP INDEX public.idx_bitcoin_utxos_address;
CREATE INDEX idx_bitcoin_utxos_address ON public.bitcoin_utxos (blockchain_id, address, status, amount_sat DESC, id);

COMMIT;
