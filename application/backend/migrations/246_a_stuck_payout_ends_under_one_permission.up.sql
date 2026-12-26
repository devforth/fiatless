BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 246 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- One permission, custom:withdrawals.end, stands in for these three, and nobody is given it by the change: a saved role
-- that should end stuck payouts gets it from a person. A role that kept an old key could be changed by nobody whose own
-- role lacks it.
UPDATE public.admin_roles AS saved
   SET permissions = saved.permissions - gone.keys
  FROM (SELECT ARRAY[
           'custom:cases.resolve',
           'custom:withdrawals.fail',
           'custom:withdrawals.fail_consumed_nonce'
       ] AS keys) AS gone
 WHERE saved.permissions ?| gone.keys;

-- A payout's page says whether the transaction a reorg took is the payout's own.
GRANT SELECT (withdrawal_id, tx_hash) ON public.signed_transaction_intents TO fiatless_admin;

COMMIT;
