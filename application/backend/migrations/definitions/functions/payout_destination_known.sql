-- Rule: answers whether the install knows a payout destination of a network, its tag included: a person approved a
--   payout to it, or a payout to it confirmed more than the approval's known_after_days ago.
-- Mechanism: read only: the approval guard stamps each payout with it and the api's payout create decides by it, by
--   idx_withdrawals_known_destinations. It runs with JIT and sequential scans off (definitions/README.md, Planner
--   settings).
-- Without it: a few small payouts could make an address known at once, and a large one to it would pass as to a
--   known customer.
CREATE OR REPLACE FUNCTION public.payout_destination_known(p_blockchain_id uuid, p_destination_address text, p_destination_tag bigint) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.withdrawals AS paid
         WHERE paid.kind = 'payout' AND paid.blockchain_id = p_blockchain_id
           AND paid.destination_address = p_destination_address
           AND COALESCE(paid.destination_tag, -1) = COALESCE(p_destination_tag, -1)
           AND (paid.approved_by IS NOT NULL OR (
                paid.status = 'confirmed' AND paid.completed_at < now() - make_interval(days => (
                    SELECT settings.known_after_days FROM public.payout_approval_settings AS settings)))))
$$;

COMMENT ON FUNCTION public.payout_destination_known(p_blockchain_id uuid, p_destination_address text, p_destination_tag bigint) IS
    'Rule: answers whether the install knows a payout destination of a network, its tag included: a person approved '
    'a payout to it, or a payout to it confirmed more than the approval''s known_after_days ago. Mechanism: read '
    'only: the approval guard stamps each payout with it and the api''s payout create decides by it, by '
    'idx_withdrawals_known_destinations. It runs with JIT and sequential scans off (definitions/README.md, Planner '
    'settings). Without it: a few small payouts could make an address known at once, and a large one to it would '
    'pass as to a known customer.';

REVOKE ALL ON FUNCTION public.payout_destination_known(p_blockchain_id uuid, p_destination_address text, p_destination_tag bigint) FROM PUBLIC;
GRANT ALL ON FUNCTION public.payout_destination_known(p_blockchain_id uuid, p_destination_address text, p_destination_tag bigint) TO fiatless_runtime;
