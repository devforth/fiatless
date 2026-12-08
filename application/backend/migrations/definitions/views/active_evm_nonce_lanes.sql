-- Rule: lists the EVM nonce allocations still live: allocated, signed, broadcast or awaiting reconciliation.
-- Mechanism: read only: the payout checks read it.
-- Without it: a payout holding a live nonce could be failed while its bytes can still land.
CREATE OR REPLACE VIEW public.active_evm_nonce_lanes AS
 SELECT nonce_state_id,
    blockchain_id,
    address,
    'withdrawal'::text AS owner_kind,
    withdrawal_id AS owner_id
   FROM public.evm_nonce_allocations allocation
  WHERE ((status)::text = ANY (ARRAY['allocated'::text, 'signed'::text, 'broadcast'::text, 'reconciliation_required'::text]));

COMMENT ON VIEW public.active_evm_nonce_lanes IS
    'Rule: lists the EVM nonce allocations still live: allocated, signed, broadcast or awaiting reconciliation. '
    'Mechanism: read only: the payout checks read it. Without it: a payout holding a live nonce could be failed '
    'while its bytes can still land.';

GRANT SELECT ON TABLE public.active_evm_nonce_lanes TO fiatless_runtime;
