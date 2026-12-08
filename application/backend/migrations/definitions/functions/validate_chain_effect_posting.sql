-- Rule: a chain-effect posting moves exactly what one canonical, confirmed effect of its network and asset moved,
--   in the effect's direction.
-- Mechanism: re-check only, deferred to commit: reads the effect and its event as the ledger guard dispatches.
-- Without it: a deposit could be credited above, below or against what the chain moved.
CREATE OR REPLACE FUNCTION public.validate_chain_effect_posting(posting public.ledger_postings) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    effect_amount numeric;
    effect_direction text;
BEGIN
    SELECT effect.amount,
           CASE WHEN effect.amount > 0 THEN 'credit' ELSE 'debit' END
      INTO effect_amount, effect_direction
      FROM public.chain_effects AS effect
      JOIN public.chain_events AS event
        ON event.id = effect.event_id
       AND event.blockchain_id = effect.blockchain_id
     WHERE effect.id = posting.chain_effect_id
       AND effect.blockchain_id = posting.blockchain_id
       AND effect.chain_asset_id = posting.chain_asset_id
       AND event.status = 'canonical'
       AND event.finality IN ('confirmed', 'finalized');
    IF NOT FOUND OR abs(effect_amount) IS DISTINCT FROM posting.amount OR
       effect_direction IS DISTINCT FROM posting.direction THEN
        RAISE EXCEPTION 'chain-effect posting must match one canonical confirmed exact effect'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

COMMENT ON FUNCTION public.validate_chain_effect_posting(posting public.ledger_postings) IS
    'Rule: a chain-effect posting moves exactly what one canonical, confirmed effect of its network and asset '
    'moved, in the effect''s direction. Mechanism: re-check only, deferred to commit: reads the effect and its '
    'event as the ledger guard dispatches. Without it: a deposit could be credited above, below or against what the'
    ' chain moved.';

REVOKE ALL ON FUNCTION public.validate_chain_effect_posting(posting public.ledger_postings) FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_chain_effect_posting(posting public.ledger_postings) TO fiatless_runtime;
