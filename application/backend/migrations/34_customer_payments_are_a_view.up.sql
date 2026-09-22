BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 34 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 34 -- customer payments for the merchant console: credits to a deposit
-- wallet from outside. A sender that is one of the network's own wallets (the
-- treasury is index 0) is a top-up, not a payment. Case folds on eip155 only.
CREATE VIEW public.customer_payments AS
SELECT wt.id,
       deposit.id          AS deposit_wallet_id,
       deposit.external_id AS customer,
       deposit.address     AS deposit_address,
       wt.blockchain_id, wt.chain_asset_id, wt.chain_transaction_id, wt.tx_hash, wt.symbol,
       wt.wallet_amount    AS amount,
       wt.state, wt.current_confirmation_count, wt.required_confirmation_count,
       wt.remaining_confirmation_count, wt.progress_percent, wt.confirmation_mode,
       wt.current_phase, wt.target_phase, wt.scanner_stale,
       wt.sender_address, wt.event_time, wt.block_position, wt.confirmed_at
  FROM public.wallet_transactions AS wt
  JOIN public.deposit_wallets AS deposit ON deposit.wallet_id = wt.wallet_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = wt.blockchain_id
 WHERE wt.wallet_amount > 0
   AND NOT EXISTS (
       SELECT 1
         FROM public.wallets AS own
         JOIN public.wallet_meta AS meta ON meta.id = own.meta_id
        WHERE meta.blockchain_id = wt.blockchain_id
          AND CASE WHEN runtime.namespace = 'eip155'
                   THEN lower(own.address) = lower(wt.sender_address)
                   ELSE own.address = wt.sender_address END);

GRANT SELECT ON TABLE public.customer_payments TO fiatless_admin;

DO $proof$
BEGIN
    IF NOT has_table_privilege('fiatless_admin', 'public.customer_payments', 'SELECT') THEN
        RAISE EXCEPTION 'fiatless_admin cannot SELECT public.customer_payments'
            USING ERRCODE = '42501';
    END IF;
END;
$proof$;

COMMIT;
