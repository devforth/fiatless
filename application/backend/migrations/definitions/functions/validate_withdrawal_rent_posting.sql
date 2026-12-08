-- Rule: a payout's rent posting is the native rent its successful, confirmed transaction charged to open the
--   destination account, from an intent this system signed to fund it (or a recovery's match of the payout).
-- Mechanism: re-check only, deferred to commit: reads the funding intent and the rent the landed transaction
--   charged through withdrawal_rent_charged.
-- Without it: the treasury could be charged rent a payout never paid, or rent for an account someone else opened.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_rent_posting(posting public.ledger_postings,
    payout_status text, spend_id uuid, spend_succeeded boolean) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF payout_status <> 'confirmed' OR
       spend_succeeded IS DISTINCT FROM TRUE THEN
        RAISE EXCEPTION 'rent settlement requires a confirmed successful withdrawal'
            USING ERRCODE = '23514';
    END IF;
    PERFORM 1
      FROM public.chain_assets AS asset
     WHERE asset.id = posting.chain_asset_id
       AND asset.blockchain_id = posting.blockchain_id
       AND asset.standard = 'native'
       AND asset.amount_model = 'atomic_integer';
    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal rent settlement must use the network native asset'
            USING ERRCODE = '23514';
    END IF;
    -- The intent this system signed must have funded the account (where a restore lost it, a recovery's match
    -- of the payout to this transfer), and the landed transaction must have paid what it posts: none where
    -- CreateIdempotent found the account open, the rest where an outsider funded its address first, more where
    -- the Rent sysvar rose; the consumed hold bounds it.
    IF NOT EXISTS (
        SELECT 1
          FROM public.signed_transaction_intents AS funded
          JOIN public.chain_transactions AS landed
            ON landed.id = spend_id
           AND landed.blockchain_id = funded.blockchain_id
           AND landed.tx_hash = funded.tx_hash
         WHERE funded.withdrawal_id = posting.withdrawal_id
           AND funded.blockchain_id = posting.blockchain_id
           AND funded.solana_rent_lamports > 0
    ) AND NOT EXISTS (
        SELECT 1
          FROM public.recovery_outflow_decisions AS decision
         WHERE decision.withdrawal_id = posting.withdrawal_id
           AND decision.chain_transaction_id = spend_id
           AND decision.decision = 'payout'
    ) THEN
        RAISE EXCEPTION 'rent settlement requires the landed intent that funded the account'
            USING ERRCODE = '23514';
    END IF;
    IF public.withdrawal_rent_charged(posting.withdrawal_id, spend_id)
       IS DISTINCT FROM posting.amount THEN
        RAISE EXCEPTION 'rent settlement requires the landed transaction to have paid the rent'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

COMMENT ON FUNCTION public.validate_withdrawal_rent_posting(posting public.ledger_postings, payout_status text, spend_id uuid, spend_succeeded boolean) IS
    'Rule: a payout''s rent posting is the native rent its successful, confirmed transaction charged to open the '
    'destination account, from an intent this system signed to fund it (or a recovery''s match of the payout). '
    'Mechanism: re-check only, deferred to commit: reads the funding intent and the rent the landed transaction '
    'charged through withdrawal_rent_charged. Without it: the treasury could be charged rent a payout never paid, '
    'or rent for an account someone else opened.';

REVOKE ALL ON FUNCTION public.validate_withdrawal_rent_posting(posting public.ledger_postings, payout_status text, spend_id uuid, spend_succeeded boolean) FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_withdrawal_rent_posting(posting public.ledger_postings, payout_status text, spend_id uuid, spend_succeeded boolean) TO fiatless_runtime;
