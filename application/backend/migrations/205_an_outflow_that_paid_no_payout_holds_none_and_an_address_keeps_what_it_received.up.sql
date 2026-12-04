BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- An operator's answer, given when acknowledging, that an outside outflow paid no payout: it holds none from then on.
-- A landed failed payout's send is a payout, so it never takes the answer; the acknowledgement guard keeps it final.
ALTER TABLE public.treasury_incidents
    ADD COLUMN paid_no_payout boolean DEFAULT false NOT NULL,
    ADD CONSTRAINT ck_treasury_incidents_paid_no_payout CHECK (
        NOT paid_no_payout OR (acknowledged_at IS NOT NULL AND kind IN ('outside_outflow', 'reserved_input_spent')));

COMMENT ON COLUMN public.treasury_incidents.paid_no_payout IS
    'The acknowledging operator answered that this outflow paid no payout, so it holds no payout it pays exactly.';

GRANT UPDATE (paid_no_payout) ON public.treasury_incidents TO fiatless_admin;

CREATE OR REPLACE FUNCTION public.payout_repeats_outflow(p_withdrawal_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $function$
    SELECT EXISTS (
        SELECT 1
          FROM public.withdrawals AS withdrawal
          JOIN public.treasury_incidents AS incident
            ON incident.blockchain_id = withdrawal.blockchain_id
           AND incident.chain_asset_id = withdrawal.chain_asset_id
           AND incident.kind IN ('outside_outflow', 'reserved_input_spent', 'failed_payout_landed')
           AND NOT incident.paid_no_payout
         WHERE withdrawal.id = p_withdrawal_id
           AND public.withdrawal_transfer_movement(withdrawal.id, incident.chain_transaction_id) = 'paid'
           AND NOT EXISTS (
               SELECT 1 FROM public.repeated_payout_releases AS released
                WHERE released.withdrawal_id = withdrawal.id
                  AND released.chain_transaction_id = incident.chain_transaction_id))
$function$;

-- An all-assets address keeps an asset whose deposits are turned off once it has received it: what it holds is still
-- swept and shown, and a block read again keeps the wallet it named. Read by the wallet's key alone (OFFSET 0), never
-- as a hash of every effect.
CREATE OR REPLACE VIEW public.deposit_wallet_accepted_assets AS
SELECT requested.deposit_wallet_id, requested.blockchain_id, requested.chain_asset_id, requested.created_at
  FROM public.deposit_wallet_requested_assets AS requested
UNION ALL
SELECT deposit.id, deposit.blockchain_id, asset.id, deposit.created_at
  FROM public.deposit_wallets AS deposit
  JOIN public.chain_assets AS asset ON asset.blockchain_id = deposit.blockchain_id
 WHERE deposit.accepts_all_assets AND asset.state = 'active'
   AND (asset.deposit_enabled OR EXISTS (
        SELECT 1 FROM public.chain_effects AS received
         WHERE received.wallet_id = deposit.wallet_id AND received.chain_asset_id = asset.id
        OFFSET 0))
   AND NOT EXISTS (SELECT 1 FROM public.deposit_wallet_requested_assets AS requested
                    WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = asset.id);

-- Home's payouts to approve and their alert read the oldest by key, never every payout.
CREATE INDEX idx_withdrawals_needs_approval ON public.withdrawals USING btree (created_at)
    WHERE kind = 'payout' AND status = 'needs_approval';

COMMIT;
