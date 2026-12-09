-- Rule: a Solana payout intent carries its asset's shape and mint, has the treasury pay its fee, and is signed
--   again only once the earlier blockhash expired past the scanner's rewind and the earlier send is not on chain.
-- Mechanism: re-check only, before the insert.
-- Without it: a payout could be paid twice: Solana has no nonce, so two signings are two includable transactions.
CREATE OR REPLACE FUNCTION public.validate_new_solana_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    asset_standard TEXT;
    asset_mint TEXT;
    live_intent UUID;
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

    -- THE SINGLE-SEND RULE, and it is Tron's rather than EVM's.
    --
    -- Solana has no nonce. Two signings commit to different blockhashes and are
    -- two independently includable transactions — the cluster will happily accept
    -- both, and the withdrawal is paid twice. Nothing on chain prevents it, so
    -- this refusal is the only thing that does.
    --
    -- A second intent needs BOTH of the arms below to pass. The first is the
    -- CLOSED window: once the cluster's block height has passed the previous
    -- last valid block height, its blockhash has aged out and no validator will
    -- ever accept it again, so re-signing is the only thing that can move the
    -- withdrawal — refusing after that would strand it forever.
    SELECT previous.id
      INTO live_intent
      FROM public.signed_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       -- Past the expiry by the 32 blocks the scanner may rewind, as solana_signed_send_is_provably_absent waits.
       AND previous.solana_last_valid_block_height + 32 >= NEW.solana_signed_at_block_height
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % whose blockhash is still valid; wait for block height %',
            NEW.withdrawal_id, live_intent, NEW.solana_signed_at_block_height
            USING ERRCODE = '55000';
    END IF;

    -- AND the closed window is not, by itself, permission to sign again.
    --
    -- A window closes whether the transaction was included or not, and this
    -- database learns which only when ingestion reaches the block. An expired
    -- intent that is already ON CHAIN has been paid; signing a second one pays
    -- the withdrawal twice, and no expiry check can see that. The recovery
    -- worker holds the same rule, but it holds it in a query it could be
    -- changed to skip — this is the one place a second payment cannot get past.
    SELECT landed_intent.id
      INTO live_intent
      FROM public.signed_transaction_intents AS landed_intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = landed_intent.blockchain_id
       AND landed.tx_hash = landed_intent.tx_hash
     WHERE landed_intent.withdrawal_id = NEW.withdrawal_id
       AND landed_intent.protocol = 'solana'
       AND landed.state <> 'reverted'
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % on chain; it cannot be signed again',
            NEW.withdrawal_id, live_intent
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_solana_transaction_intent() IS
    'Rule: a Solana payout intent carries its asset''s shape and mint, has the treasury pay its fee, and is signed '
    'again only once the earlier blockhash expired past the scanner''s rewind and the earlier send is not on chain.'
    ' Mechanism: re-check only, before the insert. Without it: a payout could be paid twice: Solana has no nonce, '
    'so two signings are two includable transactions.';

REVOKE ALL ON FUNCTION public.validate_new_solana_transaction_intent() FROM PUBLIC;

-- Rule: a Solana payout intent carries its asset's shape and mint, has the treasury pay its fee, and is signed
--   again only once the earlier blockhash expired past the scanner's rewind and the earlier send is not on chain.
-- Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = 'solana'::text)), running
--   validate_new_solana_transaction_intent.
-- Without it: a payout could be paid twice: Solana has no nonce, so two signings are two includable transactions.
CREATE OR REPLACE TRIGGER signed_transaction_intents_solana_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW WHEN (((new.protocol)::text = 'solana'::text)) EXECUTE FUNCTION public.validate_new_solana_transaction_intent();
COMMENT ON TRIGGER signed_transaction_intents_solana_guard ON public.signed_transaction_intents IS
    'Rule: a Solana payout intent carries its asset''s shape and mint, has the treasury pay its fee, and is signed '
    'again only once the earlier blockhash expired past the scanner''s rewind and the earlier send is not on chain.'
    ' Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = ''solana''::text)), '
    'running validate_new_solana_transaction_intent. Without it: a payout could be paid twice: Solana has no nonce,'
    ' so two signings are two includable transactions.';
