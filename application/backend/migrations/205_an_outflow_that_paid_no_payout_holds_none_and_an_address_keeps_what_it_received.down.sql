BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback: the previous version's catalog, behind the previous head's evidence guard.

DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSIF relation = 'payout_approval_settings' THEN
            -- Configuration, not evidence: the rollback of the migration that made it drops it with its table.
            occupied := FALSE;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

DROP INDEX public.idx_withdrawals_needs_approval;

CREATE OR REPLACE VIEW public.deposit_wallet_accepted_assets AS
SELECT requested.deposit_wallet_id, requested.blockchain_id, requested.chain_asset_id, requested.created_at
  FROM public.deposit_wallet_requested_assets AS requested
UNION ALL
SELECT deposit.id, deposit.blockchain_id, asset.id, deposit.created_at
  FROM public.deposit_wallets AS deposit
  JOIN public.chain_assets AS asset ON asset.blockchain_id = deposit.blockchain_id
 WHERE deposit.accepts_all_assets AND asset.state = 'active' AND asset.deposit_enabled
   AND NOT EXISTS (SELECT 1 FROM public.deposit_wallet_requested_assets AS requested
                    WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = asset.id);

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
         WHERE withdrawal.id = p_withdrawal_id
           AND public.withdrawal_transfer_movement(withdrawal.id, incident.chain_transaction_id) = 'paid'
           AND NOT EXISTS (
               SELECT 1 FROM public.repeated_payout_releases AS released
                WHERE released.withdrawal_id = withdrawal.id
                  AND released.chain_transaction_id = incident.chain_transaction_id))
$function$;

-- Its check, comment and grant go with it.
ALTER TABLE public.treasury_incidents DROP COLUMN paid_no_payout;

COMMIT;
