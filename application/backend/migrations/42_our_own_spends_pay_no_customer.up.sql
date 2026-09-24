BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 42 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 42 -- a transaction that takes money from one of the network's own wallets pays no
-- customer; a Bitcoin payout names no sender, so it was listed as one. The NOT below is
-- sqlfrag.SentByOwnWallet verbatim. The lower() indexes find an EIP-55 wallet without a scan.
CREATE INDEX idx_wallets_lower_address ON public.wallets (lower(address));
CREATE INDEX idx_wallets_lower_btrim_address ON public.wallets (lower(btrim(address)));

CREATE OR REPLACE VIEW public.customer_payments AS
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
  JOIN public.chain_transactions AS payment ON payment.id = wt.chain_transaction_id
 WHERE wt.wallet_amount > 0
   AND NOT ((EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = payment.sender_address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(payment.sender_address))))
		OR EXISTS (
			SELECT 1 FROM chain_events AS spent_event
			  JOIN chain_effects AS spent
			    ON spent.event_id = spent_event.id AND spent.blockchain_id = spent_event.blockchain_id
			 WHERE spent_event.chain_transaction_id = payment.id AND spent.amount < 0
			   AND (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spent.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spent.address))))));

COMMIT;
