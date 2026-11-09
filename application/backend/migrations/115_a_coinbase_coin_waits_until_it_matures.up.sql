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

-- Bitcoin Core refuses to spend a coinbase output until it is 100 blocks deep, so a coin records whether it is one
-- and no payout or consolidation selects it before then (bitcoinutxo.MatureCoin).
ALTER TABLE public.bitcoin_utxos ADD COLUMN coinbase boolean DEFAULT false NOT NULL;

COMMENT ON COLUMN public.bitcoin_utxos.coinbase IS 'A coinbase output: selected for a payout or a consolidation only once it is 100 blocks deep at the scanner''s tip.';

-- The Bitcoin decoder records no fee for a coinbase alone, so the coins already held are marked from their creator.
UPDATE public.bitcoin_utxos AS coin
   SET coinbase = true
  FROM public.chain_transactions AS creator
 WHERE creator.id = coin.chain_transaction_id
   AND creator.fee IS NULL;

COMMIT;
