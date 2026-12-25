-- Rule: an XRPL payout intent signs XRP in drops.
-- Mechanism: re-check only, before the insert.
-- Without it: a payout could be paid in a token nobody owes the customer.
CREATE OR REPLACE FUNCTION public.validate_new_xrpl_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    asset_standard TEXT;
BEGIN
    SELECT asset.standard INTO asset_standard
      FROM public.withdrawals AS withdrawal
      JOIN public.chain_assets AS asset ON asset.id = withdrawal.chain_asset_id
     WHERE withdrawal.id = NEW.withdrawal_id;

    IF asset_standard IS DISTINCT FROM 'native' THEN
        RAISE EXCEPTION 'XRPL withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;
    IF NEW.xrpl_amount_drops IS NULL THEN
        RAISE EXCEPTION 'a native XRPL intent must carry a drops amount'
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_xrpl_transaction_intent() IS
    'Rule: an XRPL payout intent signs XRP in drops. Mechanism: re-check only, before the insert. Without it: a '
    'payout could be paid in a token nobody owes the customer.';

REVOKE ALL ON FUNCTION public.validate_new_xrpl_transaction_intent() FROM PUBLIC;

-- Rule: an XRPL payout intent signs XRP in drops.
-- Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = 'xrpl'::text)), running
--   validate_new_xrpl_transaction_intent.
-- Without it: a payout could be paid in a token nobody owes the customer.
CREATE OR REPLACE TRIGGER signed_transaction_intents_xrpl_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW WHEN (((new.protocol)::text = 'xrpl'::text)) EXECUTE FUNCTION public.validate_new_xrpl_transaction_intent();
COMMENT ON TRIGGER signed_transaction_intents_xrpl_guard ON public.signed_transaction_intents IS
    'Rule: an XRPL payout intent signs XRP in drops. Mechanism: re-check only: BEFORE INSERT row trigger, when '
    '(((new.protocol)::text = ''xrpl''::text)), running validate_new_xrpl_transaction_intent. Without it: a payout '
    'could be paid in a token nobody owes the customer.';
