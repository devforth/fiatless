BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 243 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- A posting carries whether it is the treasury's, and the account's kept row sums those beside its balance. The
-- trigger that stamps the mark follows with the definitions; until then no posting is taken.
ALTER TABLE public.ledger_postings
    ADD COLUMN at_treasury boolean,
    DISABLE TRIGGER USER;
ALTER TABLE public.ledger_account_balances
    ADD COLUMN treasury_posted numeric NOT NULL DEFAULT 0;

-- The rule the kept table followed: a root is the treasury's unless it is a chain effect elsewhere or the credit of a
-- deposit gap, and a reversal goes with its root.
WITH RECURSIVE marked AS (
    SELECT root.id,
           NOT EXISTS (SELECT 1 FROM public.deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
           AND (root.source_type <> 'chain_effect' OR treasury.address IS NOT NULL) AS at_treasury
      FROM public.ledger_postings AS root
      LEFT JOIN public.chain_effects AS effect ON effect.id = root.chain_effect_id
      LEFT JOIN (
            SELECT bound.blockchain_id,
                   CASE WHEN runtime.namespace = 'eip155' THEN lower(bound.main_address)
                        ELSE bound.main_address END AS address
              FROM public.chain_signer_bindings AS bound
              JOIN public.chain_runtime_identities AS runtime USING (blockchain_id)) AS treasury
        ON treasury.blockchain_id = effect.blockchain_id AND treasury.address = effect.address
     WHERE root.reverses_posting_id IS NULL
    UNION ALL
    SELECT reversal.id, marked.at_treasury
      FROM marked
      JOIN public.ledger_postings AS reversal ON reversal.reverses_posting_id = marked.id
)
UPDATE public.ledger_postings AS posting
   SET at_treasury = marked.at_treasury
  FROM marked
 WHERE marked.id = posting.id;

ALTER TABLE public.ledger_postings
    ALTER COLUMN at_treasury SET NOT NULL,
    ENABLE TRIGGER USER;

UPDATE public.ledger_account_balances AS balance
   SET treasury_posted = summed.posted
  FROM (SELECT ledger_account_id, sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END) AS posted
          FROM public.ledger_postings
         WHERE at_treasury
         GROUP BY 1) AS summed
 WHERE summed.ledger_account_id = balance.ledger_account_id;

DO $refuse$
DECLARE
    differ record;
BEGIN
    SELECT count(*) OVER () AS assets, blockchain_id, chain_asset_id, COALESCE(kept.posted, 0) AS kept,
           COALESCE(summed.posted, 0) AS postings
      INTO differ
      FROM (SELECT account.blockchain_id, account.chain_asset_id, balance.treasury_posted AS posted
              FROM public.ledger_accounts AS account
              JOIN public.ledger_account_balances AS balance ON balance.ledger_account_id = account.id) AS summed
      FULL JOIN public.treasury_posted_balances AS kept USING (blockchain_id, chain_asset_id)
     WHERE COALESCE(kept.posted, 0) <> COALESCE(summed.posted, 0)
     ORDER BY chain_asset_id
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION 'the kept treasury total of % asset(s) is not the sum of its postings, asset % of network % among them: kept %, postings %. Nothing was changed: report this, run SELECT public.recount_treasury_posted_balances(id) FROM public.blockchains as fiatless_schema_owner, record the version before this one with fiatless migrate force, then migrate again',
            differ.assets, differ.chain_asset_id, differ.blockchain_id, differ.kept, differ.postings
            USING ERRCODE = '55000';
    END IF;
END;
$refuse$;

-- The functions that wrote and read the table, and their triggers, go with the definitions; only they read by the index.
DROP TABLE public.treasury_posted_balances;
DROP INDEX public.idx_ledger_postings_treasury_roots;

COMMIT;
