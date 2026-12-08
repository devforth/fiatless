-- Rule: lists each network whose bound treasury is its root's first address, with that address as effects spell it,
--   its history status and its family.
-- Mechanism: read only: the treasury funding checks read it.
-- Without it: money at a treasury address could be counted on a network whose treasury is bound elsewhere.
CREATE OR REPLACE VIEW public.treasury_funding_networks AS
SELECT meta.blockchain_id, meta.id AS meta_id,
       (CASE WHEN runtime.namespace = 'eip155' THEN lower(bound.main_address)
             ELSE bound.main_address END)::text AS address,
       meta.history_sync_status, treasury.id AS wallet_id, runtime.namespace
  FROM public.wallet_meta AS meta
  JOIN public.chain_signer_bindings AS bound ON bound.blockchain_id = meta.blockchain_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  JOIN public.wallets AS treasury
    ON treasury.meta_id = meta.id AND treasury.derivation_index = 0
   AND (treasury.address = bound.main_address
        OR (runtime.namespace = 'eip155' AND lower(treasury.address) = lower(bound.main_address)))
 WHERE runtime.namespace IN ('tron', 'xrpl', 'solana', 'eip155')
    OR (runtime.namespace = 'bip122' AND bound.main_address ~ '^(bc|tb|bcrt)1[qp]');

COMMENT ON VIEW public.treasury_funding_networks IS
    'Rule: lists each network whose bound treasury is its root''s first address, with that address as effects spell'
    ' it, its history status and its family. Mechanism: read only: the treasury funding checks read it. Without it:'
    ' money at a treasury address could be counted on a network whose treasury is bound elsewhere.';

GRANT SELECT ON TABLE public.treasury_funding_networks TO fiatless_runtime;
