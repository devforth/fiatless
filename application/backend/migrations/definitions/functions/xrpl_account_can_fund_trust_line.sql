-- Rule: answers whether an XRPL account's spendable XRP covers a trust line's reserve.
-- Mechanism: read only: a helper the trust line refusal calls.
-- Without it: the gateway could promise a trust line the account cannot afford.
CREATE OR REPLACE FUNCTION public.xrpl_account_can_fund_trust_line(checked_blockchain_id uuid, checked_address text) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT COALESCE(
               (SELECT reserve.xrp_balance_drops >=
                       reserve.reserve_base_drops
                         + (reserve.owner_count + 1)::bigint * reserve.reserve_increment_drops
                  FROM public.xrpl_account_reserves AS reserve
                 WHERE reserve.blockchain_id = checked_blockchain_id
                   AND reserve.account_address = checked_address),
               false);
$$;

COMMENT ON FUNCTION public.xrpl_account_can_fund_trust_line(checked_blockchain_id uuid, checked_address text) IS
    'Rule: answers whether an XRPL account''s spendable XRP covers a trust line''s reserve. Mechanism: read only: a'
    ' helper the trust line refusal calls. Without it: the gateway could promise a trust line the account cannot '
    'afford.';

REVOKE ALL ON FUNCTION public.xrpl_account_can_fund_trust_line(checked_blockchain_id uuid, checked_address text) FROM PUBLIC;
GRANT ALL ON FUNCTION public.xrpl_account_can_fund_trust_line(checked_blockchain_id uuid, checked_address text) TO fiatless_runtime;
