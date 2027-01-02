-- Rule: lists the transaction that took a payout's EVM nonce, or that of its payment a reorg took, and pays exactly this
--   payout or may once it confirms: the same payment sent again. Not one the payout signed or is confirmed on, and not
--   one a person said paid no payout.
-- Mechanism: read only: "It was not paid" and Reject refuse on it, and the console's payout page lists it. The claims and
--   the signing check do not: it holds no payout back.
-- Without it: a treasury nobody counted raises no incident for that transaction, and a counted one none before it
--   confirms, so a paid payout could end as not paid, and the merchant would pay it again.
CREATE OR REPLACE FUNCTION public.payout_paid_at_its_nonce(p_withdrawal_id uuid) RETURNS TABLE(chain_transaction_id uuid, tx_hash text)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT DISTINCT taker.id, taker.tx_hash
      FROM public.withdrawals AS payout
     CROSS JOIN LATERAL (
           SELECT lower(address) AS address, nonce FROM public.evm_nonce_allocations WHERE withdrawal_id = payout.id
           UNION ALL
           SELECT sender_address, (metadata ->> 'nonce')::numeric FROM public.chain_transactions
            WHERE id = payout.chain_transaction_id
           OFFSET 0) AS lost
     -- Each step by key alone (OFFSET 0), the nonce before the transfer's sum: an address may hold many equal credits.
     CROSS JOIN LATERAL (
           SELECT event_id FROM public.chain_effects
            WHERE chain_asset_id = payout.chain_asset_id AND amount = payout.amount
              AND address = lower(payout.destination_address) AND lost.nonce IS NOT NULL
           OFFSET 0) AS credit
     CROSS JOIN LATERAL (
           SELECT chain_transaction_id FROM public.chain_events WHERE id = credit.event_id OFFSET 0) AS event
     CROSS JOIN LATERAL (
           SELECT id, tx_hash, state FROM public.chain_transactions
            WHERE id = event.chain_transaction_id AND sender_address = lost.address
              AND (metadata ->> 'nonce')::numeric = lost.nonce
           OFFSET 0) AS taker
     WHERE payout.id = p_withdrawal_id AND payout.kind = 'payout'
       AND taker.id IS DISTINCT FROM payout.chain_transaction_id
       AND (taker.state IN ('detected', 'confirming') OR public.payout_is_paid_by(payout.id, taker.id))
       AND NOT EXISTS (
           SELECT 1 FROM public.signed_transaction_intents AS own
            WHERE own.withdrawal_id = payout.id AND own.tx_hash = taker.tx_hash)
       AND NOT EXISTS (
           SELECT 1 FROM public.treasury_incidents AS answered
            WHERE answered.chain_transaction_id = taker.id AND answered.chain_asset_id = payout.chain_asset_id
              AND answered.paid_no_payout)
$$;

REVOKE ALL ON FUNCTION public.payout_paid_at_its_nonce(p_withdrawal_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.payout_paid_at_its_nonce(p_withdrawal_id uuid) TO fiatless_runtime;
GRANT ALL ON FUNCTION public.payout_paid_at_its_nonce(p_withdrawal_id uuid) TO fiatless_admin;
