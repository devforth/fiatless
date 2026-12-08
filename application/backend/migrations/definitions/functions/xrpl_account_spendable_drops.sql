-- Rule: answers an XRPL account's XRP balance above its reserve, from the last observation.
-- Mechanism: read only: a helper the XRPL intent checks call.
-- Without it: a fee could be paid out of the reserve, which the ledger refuses.
CREATE OR REPLACE FUNCTION public.xrpl_account_spendable_drops(checked_blockchain_id uuid, checked_address text) RETURNS bigint
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT GREATEST(
               0,
               reserve.xrp_balance_drops
                 - reserve.reserve_base_drops
                 - reserve.owner_count::bigint * reserve.reserve_increment_drops
           )
      FROM public.xrpl_account_reserves AS reserve
     WHERE reserve.blockchain_id = checked_blockchain_id
       AND reserve.account_address = checked_address;
$$;

COMMENT ON FUNCTION public.xrpl_account_spendable_drops(checked_blockchain_id uuid, checked_address text) IS
    'Rule: answers an XRPL account''s XRP balance above its reserve, from the last observation. Mechanism: read '
    'only: a helper the XRPL intent checks call. Without it: a fee could be paid out of the reserve, which the '
    'ledger refuses.';

REVOKE ALL ON FUNCTION public.xrpl_account_spendable_drops(checked_blockchain_id uuid, checked_address text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.xrpl_account_spendable_drops(checked_blockchain_id uuid, checked_address text) TO fiatless_runtime;
