-- Rule: lists each EVM transaction the gateway signed that waits on its nonce: in no block yet, or taken out by a reorg
--   and sent again. Beside it: the lowest nonce of the gap just below it, where the gateway signed nothing it still
--   sends, and the newest fill asked for it.
-- Mechanism: read only: the fill door and the console's payout page read it.
-- Without it: nothing says which nonce holds a sent payout, or why a fill was refused.
CREATE OR REPLACE VIEW public.evm_waiting_nonces AS
SELECT waiting.withdrawal_id, waiting.blockchain_id, waiting.address, waiting.nonce,
       CASE WHEN waiting.nonce > 0 AND below.nonce IS DISTINCT FROM waiting.nonce - 1
            THEN COALESCE(below.nonce + 1, waiting.nonce - 1) END AS empty_nonce,
       fill.nonce AS fill_nonce, fill.status AS fill_status, fill.refusal_code AS fill_refusal_code
  FROM public.evm_nonce_allocations AS waiting
  JOIN public.signed_transaction_intents AS intent
    ON intent.evm_nonce_allocation_id = waiting.id AND intent.withdrawal_id = waiting.withdrawal_id
  JOIN public.withdrawals AS withdrawal ON withdrawal.id = waiting.withdrawal_id
  LEFT JOIN LATERAL (
       SELECT taken.nonce
         FROM (SELECT ours.nonce
                 FROM public.evm_nonce_allocations AS ours
                 JOIN public.signed_transaction_intents AS signed ON signed.evm_nonce_allocation_id = ours.id
                WHERE ours.nonce_state_id = waiting.nonce_state_id AND ours.nonce < waiting.nonce
                  -- A failed payout a reorg took is never sent again, so its nonce is free to fill.
                  AND NOT EXISTS (
                      SELECT 1
                        FROM public.withdrawals AS payout
                        JOIN public.chain_transactions AS reverted ON reverted.id = payout.chain_transaction_id
                       WHERE payout.id = ours.withdrawal_id AND payout.kind = 'payout' AND payout.status = 'failed'
                         AND reverted.tx_hash = signed.tx_hash AND reverted.state = 'reverted')
                UNION ALL
               SELECT filled.nonce
                 FROM public.evm_nonce_gap_fills AS filled
                WHERE filled.blockchain_id = waiting.blockchain_id AND filled.address = waiting.address
                  AND filled.nonce < waiting.nonce AND filled.status <> 'refused') AS taken
        ORDER BY taken.nonce DESC
        LIMIT 1) AS below ON true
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
