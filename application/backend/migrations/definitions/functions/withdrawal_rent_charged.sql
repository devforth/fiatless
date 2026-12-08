-- Rule: answers the rent a payout's landed transaction charged to open its destination account.
-- Mechanism: read only: a helper the rent posting check calls.
-- Without it: rent would post as held rather than as the chain charged it.
CREATE OR REPLACE FUNCTION public.withdrawal_rent_charged(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS numeric
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT COALESCE(-sum(effect.amount), 0)
      FROM public.withdrawals AS withdrawal
      JOIN public.chain_signer_bindings AS signer ON signer.blockchain_id = withdrawal.blockchain_id
      JOIN public.chain_assets AS native
        ON native.blockchain_id = withdrawal.blockchain_id AND native.asset_key = 'native'
      JOIN public.chain_events AS event
        ON event.chain_transaction_id = p_transaction_id
       AND event.blockchain_id = withdrawal.blockchain_id
       AND event.status = 'canonical'
       AND event.finality IN ('confirmed', 'finalized')
      JOIN public.chain_effects AS effect
        ON effect.event_id = event.id
       AND effect.blockchain_id = event.blockchain_id
       AND effect.chain_asset_id = native.id
       AND effect.kind = 'balance_delta'
       AND effect.address = signer.main_address
     WHERE withdrawal.id = p_withdrawal_id
$$;

COMMENT ON FUNCTION public.withdrawal_rent_charged(p_withdrawal_id uuid, p_transaction_id uuid) IS
    'Rule: answers the rent a payout''s landed transaction charged to open its destination account. Mechanism: read'
    ' only: a helper the rent posting check calls. Without it: rent would post as held rather than as the chain '
    'charged it.';

REVOKE ALL ON FUNCTION public.withdrawal_rent_charged(p_withdrawal_id uuid, p_transaction_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.withdrawal_rent_charged(p_withdrawal_id uuid, p_transaction_id uuid) TO fiatless_runtime;
