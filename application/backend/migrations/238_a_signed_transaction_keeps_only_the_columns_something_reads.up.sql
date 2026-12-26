BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 238 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

LOCK TABLE public.signed_transaction_intents IN ACCESS EXCLUSIVE MODE;

DO $check$
BEGIN
    -- XRPL pays XRP alone. A token's payment would lose the only copy of its amount outside its bytes.
    IF EXISTS (SELECT 1 FROM public.signed_transaction_intents
                WHERE num_nonnulls(xrpl_issued_currency, xrpl_issued_issuer, xrpl_issued_value) > 0) THEN
        RAISE EXCEPTION 'migration 238 stops: a signed XRPL transaction pays a token (xrpl_issued_value)'
            USING ERRCODE = '55000';
    END IF;
END;
$check$;

-- The bytes say what each of these said, and nothing reads them here. A column takes its checks with it. The three
-- guards that compared them leave with the definitions; until then they refuse every new Tron, Solana and XRPL intent.
ALTER TABLE public.signed_transaction_intents
    DROP COLUMN tron_contract_address,
    DROP COLUMN solana_token_mint,
    DROP COLUMN solana_fee_payer_address,
    DROP COLUMN xrpl_destination_address,
    DROP COLUMN xrpl_amount_drops,
    DROP COLUMN xrpl_fee_drops,
    DROP COLUMN xrpl_issued_currency,
    DROP COLUMN xrpl_issued_issuer,
    DROP COLUMN xrpl_issued_value,
    ADD CONSTRAINT ck_signed_transaction_intents_tron CHECK ((protocol = 'tron') = (tron_expiration IS NOT NULL)),
    ADD CONSTRAINT ck_signed_transaction_intents_solana CHECK (
        CASE
            WHEN protocol = 'solana' THEN ROW(solana_last_valid_block_height, solana_signed_at_block_height, solana_rent_lamports) IS NOT NULL
            ELSE ROW(solana_last_valid_block_height, solana_signed_at_block_height, solana_rent_lamports) IS NULL
        END
    ),
    ADD CONSTRAINT ck_signed_transaction_intents_xrpl CHECK (
        CASE
            WHEN protocol = 'xrpl' THEN ROW(xrpl_account_sequence, xrpl_last_ledger_sequence, xrpl_source_address) IS NOT NULL
            ELSE ROW(xrpl_account_sequence, xrpl_last_ledger_sequence, xrpl_source_address) IS NULL
        END
    ),
    -- Tron takes an expiration at most a day past the transaction's own time.
    ADD CONSTRAINT tron_intent_expires_within_a_day CHECK (tron_expiration - signed_at <= interval '24 hours');

COMMIT;
