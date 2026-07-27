BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $migration$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 59 rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$migration$;

-- Rolling back narrows what a withdrawal may be, so anything already recorded
-- in the widened shape has to be gone first. An SPL intent or a rent hold that
-- survived would fail the restored constraints halfway through, and a rent
-- posting cannot be deleted at all — the ledger is append-only.
DO $migration$
DECLARE
    token_intents BIGINT;
    rent_holds BIGINT;
    rent_postings BIGINT;
BEGIN
    SELECT count(*) INTO token_intents
      FROM public.solana_transaction_intents WHERE token_mint IS NOT NULL;
    SELECT count(*) INTO rent_holds
      FROM public.withdrawal_reservations WHERE purpose = 'account_rent';
    SELECT count(*) INTO rent_postings
      FROM public.project_asset_postings
     WHERE source_type = 'withdrawal_settlement' AND role = 'rent';
    IF token_intents > 0 OR rent_holds > 0 OR rent_postings > 0 THEN
        RAISE EXCEPTION
            'refusing to roll back migration 59: % SPL intents, % rent holds and % rent postings exist',
            token_intents, rent_holds, rent_postings
            USING ERRCODE = '55000';
    END IF;
END;
$migration$;

ALTER TABLE public.solana_transaction_intents
    DROP CONSTRAINT ck_solana_transaction_intents_asset_shape;
ALTER TABLE public.solana_transaction_intents
    DROP COLUMN rent_lamports,
    DROP COLUMN destination_token_account,
    DROP COLUMN source_token_account,
    DROP COLUMN token_amount,
    DROP COLUMN token_mint,
    ALTER COLUMN amount_lamports SET NOT NULL;

ALTER TABLE public.project_asset_postings
    DROP CONSTRAINT ck_project_asset_postings_source;
ALTER TABLE public.project_asset_postings
    ADD CONSTRAINT ck_project_asset_postings_source CHECK (
        (
            source_type = 'chain_effect' AND chain_effect_id IS NOT NULL AND
            withdrawal_id IS NULL AND audit_event_id IS NULL AND
            reverses_posting_id IS NULL AND
            role IN ('chain_effect', 'network_fee', 'rent', 'issuer_fee')
        ) OR (
            source_type = 'withdrawal_settlement' AND chain_effect_id IS NULL AND
            withdrawal_id IS NOT NULL AND audit_event_id IS NULL AND
            reverses_posting_id IS NULL AND
            role IN ('principal', 'network_fee')
        ) OR (
            source_type = 'operator_adjustment' AND chain_effect_id IS NULL AND
            withdrawal_id IS NULL AND audit_event_id IS NOT NULL AND
            reverses_posting_id IS NULL AND role = 'adjustment'
        ) OR (
            source_type = 'reversal' AND chain_effect_id IS NULL AND
            withdrawal_id IS NULL AND audit_event_id IS NOT NULL AND
            reverses_posting_id IS NOT NULL AND role = 'reversal'
        )
    );

ALTER TABLE public.withdrawal_reservations
    DROP CONSTRAINT withdrawal_reservations_purpose_check;
ALTER TABLE public.withdrawal_reservations
    ADD CONSTRAINT withdrawal_reservations_purpose_check CHECK (
        purpose IN ('principal', 'network_fee')
    );

-- The two functions are left as migration 59 left them. Both are supersets:
-- the Solana one admits an asset standard no withdrawal can now carry, and the
-- posting validator a role the restored CHECK above refuses before the trigger
-- ever runs. Restating either from a version that is two migrations old is how
-- a guard gets silently reverted.

COMMIT;
