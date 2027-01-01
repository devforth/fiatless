-- Rule: lists each EVM transaction the gateway signed that waits on its nonce: in no block yet, or taken out by a reorg
--   and sent again. Beside it: the lowest nonce of the gap just below it, where the gateway signed nothing it still
--   sends, and the newest fill asked for it, with why it was refused or is held back.
-- Mechanism: read only: the fill door and the console's payout page read it.
-- Without it: nothing says which nonce holds a sent payout, or why a fill was refused.
CREATE OR REPLACE VIEW public.evm_waiting_nonces AS
SELECT waiting.withdrawal_id, waiting.blockchain_id, waiting.address, waiting.nonce,
       CASE WHEN waiting.nonce > 0 AND below.nonce IS DISTINCT FROM waiting.nonce - 1
            THEN COALESCE(below.nonce + 1, waiting.nonce - 1) END AS empty_nonce,
       fill.nonce AS fill_nonce, fill.status AS fill_status,
       -- A signed fill is held back, not refused, while a payment a reorg took may land at its nonce.
       COALESCE(fill.refusal_code, CASE WHEN public.evm_payment_lost_at_nonce(
            waiting.blockchain_id, waiting.address, fill.nonce) IS NOT NULL
            THEN 'payment_at_nonce_reorged' END) AS fill_refusal_code
  FROM public.evm_nonce_allocations AS waiting
  JOIN public.signed_transaction_intents AS intent
    ON intent.evm_nonce_allocation_id = waiting.id AND intent.withdrawal_id = waiting.withdrawal_id
  JOIN public.withdrawals AS withdrawal ON withdrawal.id = waiting.withdrawal_id
  LEFT JOIN LATERAL (
       SELECT max(taken.nonce) AS nonce
         -- The nearest first, by its key: an address may have signed at thousands.
         FROM ((SELECT ours.nonce
                  FROM public.evm_nonce_allocations AS ours
                 WHERE ours.nonce_state_id = waiting.nonce_state_id AND ours.nonce < waiting.nonce
                   AND EXISTS (SELECT 1 FROM public.signed_transaction_intents AS signed
                                WHERE signed.evm_nonce_allocation_id = ours.id)
                   AND NOT public.evm_nonce_left_empty(ours.id)
                 ORDER BY ours.nonce DESC
                 LIMIT 1)
                UNION ALL
               SELECT max(filled.nonce)
                 FROM public.evm_nonce_gap_fills AS filled
                WHERE filled.blockchain_id = waiting.blockchain_id AND filled.address = waiting.address
                  AND filled.nonce < waiting.nonce AND filled.status <> 'refused') AS taken) AS below ON true
  LEFT JOIN LATERAL (
       SELECT asked.nonce, asked.status, asked.refusal_code
         FROM public.evm_nonce_gap_fills AS asked
        WHERE asked.withdrawal_id = waiting.withdrawal_id
        ORDER BY asked.created_at DESC
        LIMIT 1) AS fill ON true
 WHERE waiting.status IN ('broadcast', 'reconciliation_required')
    OR waiting.status = 'confirmed' AND (withdrawal.status = 'confirmed' OR withdrawal.kind <> 'payout') AND EXISTS (
       SELECT 1 FROM public.chain_transactions AS reverted
        WHERE reverted.id = withdrawal.chain_transaction_id AND reverted.tx_hash = intent.tx_hash
          AND reverted.state = 'reverted');

GRANT SELECT ON TABLE public.evm_waiting_nonces TO fiatless_admin;
GRANT SELECT ON TABLE public.evm_waiting_nonces TO fiatless_runtime;
