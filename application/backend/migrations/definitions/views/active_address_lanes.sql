-- Rule: lists the sending addresses payouts hold now: each signing payout's source address (or the treasury's), and
--   the address of each live EVM nonce allocation.
-- Mechanism: read only: the lane checks and the console read it.
-- Without it: a payout could start signing from an address another payout still holds.
CREATE OR REPLACE VIEW public.active_address_lanes AS
 SELECT DISTINCT blockchain_id,
    address,
    owner_kind,
    owner_id
   FROM ( SELECT withdrawal.blockchain_id,
                CASE
                    WHEN ((runtime.namespace)::text = 'eip155'::text) THEN lower(COALESCE(withdrawal.source_address, (signer.main_address)::text))
                    ELSE COALESCE(withdrawal.source_address, (signer.main_address)::text)
                END AS address,
            'withdrawal'::text AS owner_kind,
            withdrawal.id AS owner_id
           FROM ((public.withdrawals withdrawal
             JOIN public.chain_signer_bindings signer ON ((signer.blockchain_id = withdrawal.blockchain_id)))
             LEFT JOIN public.chain_runtime_identities runtime ON ((runtime.blockchain_id = withdrawal.blockchain_id)))
          WHERE ((withdrawal.status)::text = 'signing'::text)
        UNION ALL
         SELECT allocation.blockchain_id,
            allocation.address,
            'withdrawal'::text AS owner_kind,
            allocation.withdrawal_id AS owner_id
           FROM public.evm_nonce_allocations allocation
          WHERE ((allocation.status)::text = ANY (ARRAY['allocated'::text, 'signed'::text, 'broadcast'::text, 'reconciliation_required'::text]))) lane;

COMMENT ON VIEW public.active_address_lanes IS
    'Rule: lists the sending addresses payouts hold now: each signing payout''s source address (or the '
    'treasury''s), and the address of each live EVM nonce allocation. Mechanism: read only: the lane checks and the'
    ' console read it. Without it: a payout could start signing from an address another payout still holds.';

GRANT SELECT ON TABLE public.active_address_lanes TO fiatless_runtime;
