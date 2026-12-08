-- Rule: answers whether the treasury takes a root posting: anything but a chain effect, or a chain effect at the
--   network's bound treasury address.
-- Mechanism: read only: a helper the treasury totals call. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: customer deposits would count as treasury money, or treasury moves be missed.
CREATE OR REPLACE FUNCTION public.treasury_takes_root(source_type text, chain_effect_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
    SELECT source_type <> 'chain_effect' OR EXISTS (
        SELECT 1
          FROM public.chain_effects AS effect
          JOIN public.chain_signer_bindings AS bound ON bound.blockchain_id = effect.blockchain_id
          JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = bound.blockchain_id
         WHERE effect.id = chain_effect_id
           AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(bound.main_address)
                                     ELSE bound.main_address END)
$$;

COMMENT ON FUNCTION public.treasury_takes_root(source_type text, chain_effect_id uuid) IS
    'Rule: answers whether the treasury takes a root posting: anything but a chain effect, or a chain effect at the'
    ' network''s bound treasury address. Mechanism: read only: a helper the treasury totals call. It runs with JIT '
    'and sequential scans off (definitions/README.md, Planner settings). Without it: customer deposits would count '
    'as treasury money, or treasury moves be missed.';

REVOKE ALL ON FUNCTION public.treasury_takes_root(source_type text, chain_effect_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.treasury_takes_root(source_type text, chain_effect_id uuid) TO fiatless_runtime;
