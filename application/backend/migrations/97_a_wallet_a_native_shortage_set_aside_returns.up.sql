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

-- A project short of native for a sweep's fee hold no longer counts toward setting a wallet aside. The trigger's
-- refusal reached the count as reservation_failed with no SQLSTATE: every sweep wallet counted under that code returns
-- to its lane once, each with an audit row. One that fails five more times the same way is set aside again.
WITH returned AS (
    DELETE FROM public.lane_item_quarantine
     WHERE lane = 'sweep_item' AND failure_code = 'reservation_failed'
    RETURNING id, item_id, chain_asset_id, blockchain_id, status, consecutive_failures, first_failed_at
)
INSERT INTO public.audit_events (
    id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at, created_at
)
SELECT gen_random_uuid(), 'system', 'migration-97', 'lane_items.return', 'lane_item_quarantine', returned.id::text,
       jsonb_build_object(
           'lane', 'sweep_item', 'deposit_wallet_id', returned.item_id,
           'chain_asset_id', returned.chain_asset_id, 'blockchain_id', returned.blockchain_id,
           'status', returned.status, 'consecutive_failures', returned.consecutive_failures,
           'first_failed_at', returned.first_failed_at, 'failure_code', 'reservation_failed',
           'reason', 'a native shortage no longer sets a sweep wallet aside'),
       clock_timestamp(), clock_timestamp()
  FROM returned;

COMMIT;
