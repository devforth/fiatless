-- Rule: answers whether nothing a payout signed can land any more. A payout that signed nothing has proven nothing.
-- Mechanism: read only: the proof the payout lifecycle check, the lanes and the operator doors ask before a payout is
--   signed again or its money goes back.
-- Without it: a payout could be signed again while its first transaction can still land, and be paid twice.
CREATE OR REPLACE FUNCTION public.signed_sends_are_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT COALESCE(bool_and(public.signed_intent_may_land(signed) IS FALSE), FALSE)
      FROM public.signed_transaction_intents AS signed
     WHERE signed.withdrawal_id = checked_withdrawal_id
       AND signed.blockchain_id = checked_blockchain_id;
$$;

COMMENT ON FUNCTION public.signed_sends_are_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) IS
    'Rule: answers whether nothing a payout signed can land any more. A payout that signed nothing has proven nothing.'
    ' Mechanism: read only: the proof the payout lifecycle check, the lanes and the operator doors ask before a payout '
    'is signed again or its money goes back. Without it: a payout could be signed again while its first transaction '
    'can still land, and be paid twice.';

REVOKE ALL ON FUNCTION public.signed_sends_are_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.signed_sends_are_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) TO fiatless_runtime;
