-- Rule: an address as effects store it: lower case on EVM, as written elsewhere.
-- Mechanism: read only, inlined: it sets no search_path, since a SET clause stops the planner inlining it, and
--   calls only built-ins.
-- Without it: a movement and its wallet could be matched under two spellings of one address.
CREATE OR REPLACE FUNCTION public.effect_address_spelling(namespace text, address text) RETURNS text
    LANGUAGE sql IMMUTABLE
    AS $$
    SELECT CASE WHEN namespace = 'eip155' THEN pg_catalog.lower(address) ELSE address END
$$;

COMMENT ON FUNCTION public.effect_address_spelling(namespace text, address text) IS
    'Rule: an address as effects store it: lower case on EVM, as written elsewhere. Mechanism: read only, inlined: '
    'it sets no search_path, since a SET clause stops the planner inlining it, and calls only built-ins. Without '
    'it: a movement and its wallet could be matched under two spellings of one address.';

REVOKE ALL ON FUNCTION public.effect_address_spelling(namespace text, address text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.effect_address_spelling(namespace text, address text) TO fiatless_runtime;
GRANT ALL ON FUNCTION public.effect_address_spelling(namespace text, address text) TO fiatless_admin;
