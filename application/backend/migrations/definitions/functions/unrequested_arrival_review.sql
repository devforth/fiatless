-- Rule: a short digest of the arrivals an operator reviewed, so a decision applies only to the arrivals it saw.
-- Mechanism: read only: the console's arrival doors compare it before deciding.
-- Without it: an operator's accept or dismiss could cover arrivals that came in after they looked.
CREATE OR REPLACE FUNCTION public.unrequested_arrival_review(chain_effect_ids uuid[]) RETURNS text
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT left(encode(sha256(convert_to(COALESCE(string_agg(id::text, ',' ORDER BY id), ''), 'UTF8')), 'hex'), 16)
      FROM unnest(chain_effect_ids) AS id
$$;

CREATE OR REPLACE FUNCTION public.unrequested_arrival_review(deposit_wallet_id uuid, chain_asset_id uuid) RETURNS text
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT public.unrequested_arrival_review(ARRAY(
        SELECT arrival.chain_effect_id
          FROM public.unrequested_arrivals AS arrival
         WHERE arrival.deposit_wallet_id = unrequested_arrival_review.deposit_wallet_id
           AND arrival.chain_asset_id = unrequested_arrival_review.chain_asset_id
           AND NOT EXISTS (SELECT 1 FROM public.unrequested_arrival_dismissals AS dismissal
                            WHERE dismissal.chain_effect_id = arrival.chain_effect_id)))
$$;

COMMENT ON FUNCTION public.unrequested_arrival_review(chain_effect_ids uuid[]) IS
    'Rule: a short digest of the arrivals an operator reviewed, so a decision applies only to the arrivals it saw. '
    'Mechanism: read only: the console''s arrival doors compare it before deciding. Without it: an operator''s '
    'accept or dismiss could cover arrivals that came in after they looked.';
COMMENT ON FUNCTION public.unrequested_arrival_review(deposit_wallet_id uuid, chain_asset_id uuid) IS
    'Rule: a short digest of the arrivals an operator reviewed, so a decision applies only to the arrivals it saw. '
    'Mechanism: read only: the console''s arrival doors compare it before deciding. Without it: an operator''s '
    'accept or dismiss could cover arrivals that came in after they looked.';

REVOKE ALL ON FUNCTION public.unrequested_arrival_review(chain_effect_ids uuid[]) FROM PUBLIC;
GRANT ALL ON FUNCTION public.unrequested_arrival_review(chain_effect_ids uuid[]) TO fiatless_runtime;

REVOKE ALL ON FUNCTION public.unrequested_arrival_review(deposit_wallet_id uuid, chain_asset_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.unrequested_arrival_review(deposit_wallet_id uuid, chain_asset_id uuid) TO fiatless_runtime;
