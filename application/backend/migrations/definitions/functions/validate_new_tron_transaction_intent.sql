-- Rule: a Tron payout intent expires within a day and names its asset's own contract, or none for a native transfer.
-- Mechanism: re-check only, before the insert.
-- Without it: a payout could sign another token than the one its hold covers, or stay unproven for longer than a day.
CREATE OR REPLACE FUNCTION public.validate_new_tron_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    asset_standard TEXT;
    asset_contract TEXT;
BEGIN
    -- Tron takes an expiration at most a day past the transaction's time, which is its signing time.
    IF NEW.tron_expiration > NEW.signed_at + interval '24 hours' THEN
        RAISE EXCEPTION 'a Tron intent expires at most a day after it was signed'
            USING ERRCODE = '23514', CONSTRAINT = 'tron_intent_expires_within_a_day';
    END IF;

    -- A native transfer carries no contract; a token transfer must name the
    -- exact contract of the withdrawal's own asset. Sending a different token
    -- than the one reserved would move value the ledger never held.
    SELECT asset.standard, asset.identity ->> 'contract_address'
      INTO asset_standard, asset_contract
      FROM public.chain_assets AS asset
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;
    IF asset_standard = 'native' THEN
        IF NEW.tron_contract_address IS NOT NULL THEN
            RAISE EXCEPTION 'native Tron transfer must not name a contract'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'tron_trc20' THEN
        IF NEW.tron_contract_address IS DISTINCT FROM asset_contract THEN
            RAISE EXCEPTION 'Tron token transfer must name its own asset contract'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'Tron withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_tron_transaction_intent() IS
    'Rule: a Tron payout intent expires within a day and names its asset''s own contract, or none for a native '
    'transfer. Mechanism: re-check only, before the insert. Without it: a payout could sign another token than the '
    'one its hold covers, or stay unproven for longer than a day.';

REVOKE ALL ON FUNCTION public.validate_new_tron_transaction_intent() FROM PUBLIC;

-- Rule: a Tron payout intent expires within a day and names its asset's own contract, or none for a native transfer.
-- Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = 'tron'::text)), running
--   validate_new_tron_transaction_intent.
-- Without it: a payout could sign another token than the one its hold covers, or stay unproven for longer than a day.
CREATE OR REPLACE TRIGGER signed_transaction_intents_tron_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW WHEN (((new.protocol)::text = 'tron'::text)) EXECUTE FUNCTION public.validate_new_tron_transaction_intent();
COMMENT ON TRIGGER signed_transaction_intents_tron_guard ON public.signed_transaction_intents IS
    'Rule: a Tron payout intent expires within a day and names its asset''s own contract, or none for a native '
    'transfer. Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = ''tron''::text)), '
    'running validate_new_tron_transaction_intent. Without it: a payout could sign another token than the one its '
    'hold covers, or stay unproven for longer than a day.';
