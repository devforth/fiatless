-- Rule: the advisory lock key a request for an asset and the naming of its arrivals share.
-- Mechanism: advisory lock key, never changed: two releases computing different keys would not exclude each other.
-- Without it: an arrival could be named unrequested while a request for its asset commits.
CREATE OR REPLACE FUNCTION public.unrequested_arrival_naming_key(deposit_wallet_id uuid, chain_asset_id uuid) RETURNS bigint
    LANGUAGE sql IMMUTABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT hashtextextended('fiatless:unrequested_arrival_naming:' || chain_asset_id::text, 0)
$$;

COMMENT ON FUNCTION public.unrequested_arrival_naming_key(deposit_wallet_id uuid, chain_asset_id uuid) IS
    'Rule: the advisory lock key a request for an asset and the naming of its arrivals share. Mechanism: advisory '
    'lock key, never changed: two releases computing different keys would not exclude each other. Without it: an '
    'arrival could be named unrequested while a request for its asset commits.';

REVOKE ALL ON FUNCTION public.unrequested_arrival_naming_key(deposit_wallet_id uuid, chain_asset_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.unrequested_arrival_naming_key(deposit_wallet_id uuid, chain_asset_id uuid) TO fiatless_runtime;
