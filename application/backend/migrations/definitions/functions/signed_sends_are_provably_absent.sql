-- Rule: answers whether nothing a payout signed can land any more. A payout that signed nothing has proven nothing.
-- Mechanism: read only: the proof the payout lifecycle check, the lanes and the operator doors ask before a payout is
--   signed again or its money goes back.
-- Without it: a payout could be signed again while its first transaction can still land, and be paid twice.
CREATE OR REPLACE FUNCTION public.signed_sends_are_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    -- By the payout's key alone (OFFSET 0): on stale statistics the network's index was read whole beside it.
    SELECT COALESCE(bool_and(public.signed_intent_may_land(own.signed) IS FALSE), FALSE)
      FROM (SELECT signed FROM public.signed_transaction_intents AS signed
             WHERE signed.withdrawal_id = checked_withdrawal_id OFFSET 0) AS own
     WHERE (own.signed).blockchain_id = checked_blockchain_id;
$$;

GRANT ALL ON FUNCTION public.signed_sends_are_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) TO fiatless_runtime;
