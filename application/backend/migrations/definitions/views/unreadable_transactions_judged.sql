-- Rule: says of each unreadable transaction whether it is ours: true only on proof, a signature of one of the install's
--   own addresses, shown in whichever block held it, or the id of a send the gateway signed; false when the node's
--   answer names another sender for sure; else NULL.
-- Mechanism: read only: the scanner's skip question and unreadable_transactions_waiting read it.
-- Without it: a payout of ours could be skipped, and would then be sent again.
CREATE OR REPLACE VIEW public.unreadable_transactions_judged AS
SELECT unread.blockchain_id, unread.block_position, unread.block_hash, unread.tx_hash, unread.asked_at,
       unread.skip_audit_event_id,
       CASE WHEN own.addresses && shown.signers
              OR EXISTS (SELECT 1 FROM public.signed_transaction_intents AS sent
                          WHERE sent.blockchain_id = unread.blockchain_id AND sent.tx_hash = unread.tx_hash) THEN true
            WHEN unread.sender IS NOT NULL AND unread.sender <> ALL (own.addresses) THEN false
       END AS ours
  FROM public.unreadable_transactions AS unread
 CROSS JOIN LATERAL (SELECT ARRAY(
       SELECT unnest(block.signers) FROM public.unreadable_transactions AS block
        WHERE block.blockchain_id = unread.blockchain_id AND block.tx_hash = unread.tx_hash) AS signers) AS shown
 CROSS JOIN LATERAL (SELECT ARRAY(
       SELECT wallet.address FROM public.wallets AS wallet
         JOIN public.wallet_meta AS root ON root.id = wallet.meta_id
        WHERE root.blockchain_id = unread.blockchain_id AND wallet.address = ANY (unread.sender || shown.signers)
        UNION ALL
       SELECT bound.main_address FROM public.chain_signer_bindings AS bound
        WHERE bound.blockchain_id = unread.blockchain_id
          AND bound.main_address = ANY (unread.sender || shown.signers)) AS addresses) AS own;

GRANT SELECT ON TABLE public.unreadable_transactions_judged TO fiatless_runtime;
