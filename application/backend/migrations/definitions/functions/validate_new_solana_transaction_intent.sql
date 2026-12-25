-- Rule: a Solana payout intent carries its asset's shape and mint, and has the treasury pay its fee.
-- Mechanism: re-check only, before the insert.
-- Without it: a payout could move another token than the one its hold covers, or charge its fee to another account.
CREATE OR REPLACE FUNCTION public.validate_new_solana_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    asset_standard TEXT;
    asset_mint TEXT;
BEGIN
    SELECT asset.standard, asset.identity ->> 'mint'
      INTO asset_standard, asset_mint
      FROM public.chain_assets AS asset
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;

    -- The asset decides the shape, and the shape is not the signer's to choose.
    -- A native withdrawal signed as a token transfer would move a token the
    -- ledger is holding SOL against, and the reverse moves SOL against a token
    -- hold. Both settle, and both settle the wrong account.
    IF asset_standard = 'native' THEN
        IF NEW.solana_token_mint IS NOT NULL THEN
            RAISE EXCEPTION 'a native Solana intent names no mint'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'solana_spl' THEN
        IF NEW.solana_token_mint IS NULL THEN
            RAISE EXCEPTION 'an SPL Solana intent must carry its mint'
                USING ERRCODE = '23514';
        END IF;
        -- Compared EXACTLY. A mint is base58 and case significant, and the
        -- allowlisted identity is the only spelling the decoder will ever match,
        -- so an intent naming a different one describes a transfer this system
        -- would never see land.
        IF asset_mint IS NULL OR NEW.solana_token_mint <> asset_mint THEN
            RAISE EXCEPTION
                'Solana intent mint % is not the withdrawal asset''s mint', NEW.solana_token_mint
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'Solana withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- The treasury pays the fee of every Solana send of ours, a sweep's too.
    IF NOT EXISTS (
        SELECT 1 FROM public.chain_signer_bindings AS signer
         WHERE signer.blockchain_id = NEW.blockchain_id AND signer.main_address = NEW.solana_fee_payer_address) THEN
        RAISE EXCEPTION 'a Solana intent''s fee payer is its network''s treasury, not %',
            NEW.solana_fee_payer_address
            USING ERRCODE = '23514', CONSTRAINT = 'solana_fee_payer_is_the_treasury';
    END IF;

    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_solana_transaction_intent() IS
    'Rule: a Solana payout intent carries its asset''s shape and mint, and has the treasury pay its fee. Mechanism: '
    're-check only, before the insert. Without it: a payout could move another token than the one its hold covers, '
    'or charge its fee to another account.';

REVOKE ALL ON FUNCTION public.validate_new_solana_transaction_intent() FROM PUBLIC;

-- Rule: a Solana payout intent carries its asset's shape and mint, and has the treasury pay its fee.
-- Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = 'solana'::text)), running
--   validate_new_solana_transaction_intent.
-- Without it: a payout could move another token than the one its hold covers, or charge its fee to another account.
CREATE OR REPLACE TRIGGER signed_transaction_intents_solana_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW WHEN (((new.protocol)::text = 'solana'::text)) EXECUTE FUNCTION public.validate_new_solana_transaction_intent();
COMMENT ON TRIGGER signed_transaction_intents_solana_guard ON public.signed_transaction_intents IS
    'Rule: a Solana payout intent carries its asset''s shape and mint, and has the treasury pay its fee. Mechanism: '
    're-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = ''solana''::text)), running '
    'validate_new_solana_transaction_intent. Without it: a payout could move another token than the one its hold '
    'covers, or charge its fee to another account.';
