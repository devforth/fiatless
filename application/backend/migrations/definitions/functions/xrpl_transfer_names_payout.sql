-- Rule: answers whether an XRPL transfer carries the payout's destination tag.
-- Mechanism: read only: a helper the transfer classifier calls.
-- Without it: a transfer to the same account for another customer could settle this payout.
CREATE OR REPLACE FUNCTION public.xrpl_transfer_names_payout(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                WHERE signed.withdrawal_id = withdrawal.id
                  AND signed.blockchain_id = landed.blockchain_id
                  AND signed.tx_hash = landed.tx_hash)
        -- A row with no key reads NULL here, which matches nothing.
        OR (landed.metadata -> 'destination_tag' = COALESCE(to_jsonb(withdrawal.destination_tag), 'null'::jsonb)
            AND landed.recipient_address = withdrawal.destination_address)
      FROM public.withdrawals AS withdrawal
      JOIN public.chain_transactions AS landed
        ON landed.id = p_transaction_id
       AND landed.blockchain_id = withdrawal.blockchain_id
     WHERE withdrawal.id = p_withdrawal_id
$$;

COMMENT ON FUNCTION public.xrpl_transfer_names_payout(p_withdrawal_id uuid, p_transaction_id uuid) IS
    'Rule: answers whether an XRPL transfer carries the payout''s destination tag. Mechanism: read only: a helper '
    'the transfer classifier calls. Without it: a transfer to the same account for another customer could settle '
    'this payout.';

REVOKE ALL ON FUNCTION public.xrpl_transfer_names_payout(p_withdrawal_id uuid, p_transaction_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.xrpl_transfer_names_payout(p_withdrawal_id uuid, p_transaction_id uuid) TO fiatless_runtime;
