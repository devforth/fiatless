-- Rule: an EVM payout's fee was paid by the bound signer: the transaction's sender is its main address, compared
--   case-folded, as EVM addresses are.
-- Mechanism: re-check only: compares the sender the decoder recorded; the fee posting's check calls it.
-- Without it: the treasury could post a fee that another account paid.
CREATE OR REPLACE FUNCTION public.evm_withdrawal_fee_sender_proved(spend_sender text, signer_address text) RETURNS boolean
    LANGUAGE sql IMMUTABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT signer_address IS NOT NULL AND lower(spend_sender) IS NOT DISTINCT FROM lower(signer_address)
$$;

COMMENT ON FUNCTION public.evm_withdrawal_fee_sender_proved(spend_sender text, signer_address text) IS
    'Rule: an EVM payout''s fee was paid by the bound signer: the transaction''s sender is its main address, '
    'compared case-folded, as EVM addresses are. Mechanism: re-check only: compares the sender the decoder '
    'recorded; the fee posting''s check calls it. Without it: the treasury could post a fee that another account '
    'paid.';

REVOKE ALL ON FUNCTION public.evm_withdrawal_fee_sender_proved(spend_sender text, signer_address text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_withdrawal_fee_sender_proved(spend_sender text, signer_address text) TO fiatless_runtime;
