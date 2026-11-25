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

-- The merchant API compares a coin code without regard to case, so "USDT" and "usdt" must be one coin. Two codes that
-- differ only by case stop the upgrade, named, before the index would refuse them without saying which to rename.
DO $refuse$
DECLARE
    clash text;
BEGIN
    SELECT string_agg(code, ', ' ORDER BY code) INTO clash
      FROM public.coins
     WHERE lower(code) IN (SELECT lower(code) FROM public.coins GROUP BY lower(code) HAVING count(*) > 1);
    IF clash IS NOT NULL THEN
        RAISE EXCEPTION 'coin codes % differ only by case; rename all but one of each before this upgrade', clash
            USING ERRCODE = '23505';
    END IF;
END;
$refuse$;

CREATE UNIQUE INDEX uq_coins_lower_code ON public.coins (lower((code)::text));

COMMIT;
