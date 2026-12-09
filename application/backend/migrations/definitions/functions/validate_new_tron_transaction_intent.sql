-- Rule: a Tron payout intent expires within a day, names its asset's own contract or none, and is signed again only
--   once every earlier send is expired, not in flight and not on chain.
-- Mechanism: re-check only, before the insert.
-- Without it: a payout could be paid twice by two signed transactions inside one inclusion window.
CREATE OR REPLACE FUNCTION public.validate_new_tron_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    asset_standard TEXT;
    asset_contract TEXT;
    live_intent UUID;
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

    -- The single-send rule, and the reason these columns exist. A previous intent
    -- blocks a new signing unless it is provably dead. Three arms, each closing
    -- a different way a second signed transaction could join the first on chain:
    --
    --   1. its inclusion window is still open, so a node could still accept it;
    --   2. a send is in flight right now, so its outcome is not yet observed;
    --   3. it already reached the chain, whatever a node replied at the time.
    --
    -- An ambiguous or even accepted send that expired without ever appearing is
    -- deliberately NOT blocking: expiration is Tron's definitive proof that a
    -- transaction can no longer be included, and refusing to re-sign after it
    -- would strand the withdrawal forever.
    SELECT previous.id
      INTO live_intent
      FROM public.signed_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND (
           previous.tron_expiration > clock_timestamp() OR
           EXISTS (
               SELECT 1
                 FROM public.outbound_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id = previous.id
                  AND attempt.status = 'started'
           ) OR
           EXISTS (
               SELECT 1
                 FROM public.chain_transactions AS landed
                WHERE landed.blockchain_id = previous.blockchain_id
                  AND landed.tx_hash = previous.tx_hash
                  AND landed.state <> 'reverted'
           )
       )
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'Tron withdrawal % already has a signed transaction that can still be included (%)',
            NEW.withdrawal_id, live_intent
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_tron_transaction_intent() IS
    'Rule: a Tron payout intent expires within a day, names its asset''s own contract or none, and is signed again '
    'only once every earlier send is expired, not in flight and not on chain. Mechanism: re-check only, before the '
    'insert. Without it: a payout could be paid twice by two signed transactions inside one inclusion window.';

REVOKE ALL ON FUNCTION public.validate_new_tron_transaction_intent() FROM PUBLIC;

-- Rule: a Tron payout intent expires within a day, names its asset's own contract or none, and is signed again only
--   once every earlier send is expired, not in flight and not on chain.
-- Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = 'tron'::text)), running
--   validate_new_tron_transaction_intent.
-- Without it: a payout could be paid twice by two signed transactions inside one inclusion window.
CREATE OR REPLACE TRIGGER signed_transaction_intents_tron_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW WHEN (((new.protocol)::text = 'tron'::text)) EXECUTE FUNCTION public.validate_new_tron_transaction_intent();
COMMENT ON TRIGGER signed_transaction_intents_tron_guard ON public.signed_transaction_intents IS
    'Rule: a Tron payout intent expires within a day, names its asset''s own contract or none, and is signed again '
    'only once every earlier send is expired, not in flight and not on chain. Mechanism: re-check only: BEFORE '
    'INSERT row trigger, when (((new.protocol)::text = ''tron''::text)), running '
    'validate_new_tron_transaction_intent. Without it: a payout could be paid twice by two signed transactions '
    'inside one inclusion window.';
