-- Rule: shows for each network's custody root the highest index its seed has handed out on any network, as the raise of
--   the deposit index reads it, and the last error of a treasury history that still tries.
-- Mechanism: read only: the console's network page reads it.
-- Without it: the page could show an index the raise refuses, or a history that keeps failing as only pending.
CREATE OR REPLACE VIEW public.network_custody_roots AS
SELECT meta.id, meta.blockchain_id,
       (SELECT max(shared.last_index) FROM public.wallet_meta AS shared
         WHERE shared.blockchain_id = meta.blockchain_id OR shared.blockchain_id IN (
               SELECT sharer.blockchain_id FROM public.chain_signer_bindings AS own
                 JOIN public.chain_signer_bindings AS sharer
                   ON sharer.main_address = own.main_address AND sharer.main_derivation_path = own.main_derivation_path
                WHERE own.blockchain_id = meta.blockchain_id)) AS last_index,
       (SELECT walk.last_error
          FROM public.wallets AS treasury
          JOIN public.history_backfill_jobs AS walk ON walk.wallet_id = treasury.id
         WHERE treasury.meta_id = meta.id AND treasury.derivation_index = 0 AND walk.deposit_wallet_id IS NULL
           AND walk.status IN ('pending', 'running') AND walk.last_error IS NOT NULL
         ORDER BY walk.last_error_at DESC LIMIT 1) AS history_error
  FROM public.wallet_meta AS meta;

GRANT SELECT ON TABLE public.network_custody_roots TO fiatless_admin;
