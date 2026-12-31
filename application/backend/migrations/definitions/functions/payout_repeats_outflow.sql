-- Rule: answers whether a transaction already paid this payout, or still may (payout_held_by).
-- Mechanism: read only: the claims and the signing check ask it.
-- Without it: a payout another transfer paid, or a failed one still can, could be sent again.
CREATE OR REPLACE FUNCTION public.payout_repeats_outflow(p_withdrawal_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (SELECT 1 FROM public.payout_held_by(p_withdrawal_id))
$$;

GRANT ALL ON FUNCTION public.payout_repeats_outflow(p_withdrawal_id uuid) TO fiatless_runtime;
