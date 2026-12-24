BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 221 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Every customer address accepts every active asset now, so what one received earlier in an asset it had not asked for
-- is named as its own, as enabling an asset names it; the confirmation worker posts and announces it. An address and
-- asset an operator once dismissed stay out: the balance check shows them as a deposit gap.
WITH named AS (
    UPDATE public.chain_effects AS effect SET wallet_id = deposit.wallet_id
      FROM public.deposit_wallets AS deposit
      JOIN public.chain_assets AS asset ON asset.blockchain_id = deposit.blockchain_id AND asset.state = 'active'
      LEFT JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = deposit.blockchain_id
     WHERE effect.wallet_id IS NULL AND effect.blockchain_id = deposit.blockchain_id
       AND effect.chain_asset_id = asset.id
       AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(btrim(deposit.address))
                                 ELSE deposit.address END
       AND NOT EXISTS (SELECT 1 FROM public.unrequested_arrival_dismissals AS dismissal
                         JOIN public.unrequested_arrival_incidents AS incident ON incident.id = dismissal.incident_id
                        WHERE incident.deposit_wallet_id = deposit.id AND incident.chain_asset_id = asset.id)
    RETURNING effect.event_id
)
INSERT INTO public.ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
SELECT DISTINCT event.chain_transaction_id, event.blockchain_id, 'deposit'
  FROM named JOIN public.chain_events AS event ON event.id = named.event_id
 WHERE event.chain_transaction_id IS NOT NULL
ON CONFLICT (chain_transaction_id, role) DO NOTHING;

COMMIT;
