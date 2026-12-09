-- Rule: an XRPL payout intent signs its payout's exact asset and amount, refuses by name a trust line or reserve
--   that cannot carry it, and is signed again only at the same sequence or once an earlier one's window closed and
--   it did not land.
-- Mechanism: re-check only, before the insert.
-- Without it: a payout could be paid twice, or in an issuer's currency nobody owes the customer.
CREATE OR REPLACE FUNCTION public.validate_new_xrpl_transaction_intent() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    withdrawal_amount NUMERIC;
    asset_standard TEXT;
    asset_currency TEXT;
    asset_issuer TEXT;
    source_refusal TEXT;
    destination_refusal TEXT;
    spendable BIGINT;
    conflicting_intent UUID;
    conflicting_sequence BIGINT;
    conflicting_hash TEXT;
BEGIN
    SELECT withdrawal.amount,
           asset.standard,
           asset.identity ->> 'currency',
           asset.identity ->> 'issuer'
      INTO withdrawal_amount, asset_standard, asset_currency, asset_issuer
      FROM public.withdrawals AS withdrawal
      JOIN public.chain_assets AS asset ON asset.id = withdrawal.chain_asset_id
     WHERE withdrawal.id = NEW.withdrawal_id;

    IF asset_standard = 'native' THEN
        IF NEW.xrpl_amount_drops IS NULL THEN
            RAISE EXCEPTION 'a native XRPL intent must carry a drops amount'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'xrpl_issued' THEN
        IF NEW.xrpl_issued_value IS NULL THEN
            RAISE EXCEPTION 'an XRPL issued-currency intent must carry an issued amount'
                USING ERRCODE = '23514';
        END IF;
        -- The signed Amount object must name the asset the withdrawal is FOR.
        -- Two issuers' 'USD' are different money; a signature naming the wrong
        -- one would pay the customer in an asset nobody owes them, out of a
        -- balance this deployment never held.
        IF NEW.xrpl_issued_currency IS DISTINCT FROM asset_currency OR
           NEW.xrpl_issued_issuer IS DISTINCT FROM asset_issuer THEN
            RAISE EXCEPTION
                'XRPL issued intent signs %/% but the withdrawal is for %/%',
                NEW.xrpl_issued_currency, NEW.xrpl_issued_issuer, asset_currency, asset_issuer
                USING ERRCODE = '23514';
        END IF;
        IF NEW.xrpl_issued_value IS DISTINCT FROM withdrawal_amount THEN
            RAISE EXCEPTION
                'XRPL issued intent signs % but the withdrawal is for %',
                NEW.xrpl_issued_value, withdrawal_amount
                USING ERRCODE = '23514';
        END IF;

        -- Each refusal by name. An operator who has to provision a trust line
        -- has a different job from one who has to get authorized or raise a
        -- limit, and a single 'cannot pay' would tell them none of it.
        source_refusal := public.xrpl_trust_line_refusal(
            NEW.blockchain_id, NEW.xrpl_source_address, NEW.chain_asset_id,
            NEW.xrpl_issued_value, 'send');
        IF source_refusal IS NOT NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % %',
                NEW.xrpl_source_address, source_refusal
                USING ERRCODE = '55000';
        END IF;
        destination_refusal := public.xrpl_trust_line_refusal(
            NEW.blockchain_id, NEW.xrpl_destination_address, NEW.chain_asset_id,
            NEW.xrpl_issued_value, 'receive');
        IF destination_refusal IS NOT NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: destination % %',
                NEW.xrpl_destination_address, destination_refusal
                USING ERRCODE = '55000';
        END IF;

        -- The fee is XRP even when the payment is not, and it must come from
        -- OUTSIDE the account's reserve. An account whose whole balance is
        -- reserve holds a full IOU balance it cannot move at all.
        spendable := public.xrpl_account_spendable_drops(
            NEW.blockchain_id, NEW.xrpl_source_address);
        IF spendable IS NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % has no observed XRP reserve state',
                NEW.xrpl_source_address
                USING ERRCODE = '55000';
        END IF;
        IF spendable < NEW.xrpl_fee_drops THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % has % spendable drops and the fee is %',
                NEW.xrpl_source_address, spendable, NEW.xrpl_fee_drops
                USING ERRCODE = '55000';
        END IF;
    ELSE
        RAISE EXCEPTION 'XRPL withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- THE SINGLE-SEND RULE, per signing: each at another sequence must be past its window, and none may have landed.
    SELECT previous.id, previous.xrpl_account_sequence
      INTO conflicting_intent, conflicting_sequence
      FROM public.signed_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.xrpl_account_sequence IS DISTINCT FROM NEW.xrpl_account_sequence
       AND (NOT EXISTS (
                SELECT 1
                  FROM public.chain_sync_checkpoints AS checkpoint
                 WHERE checkpoint.blockchain_id = previous.blockchain_id
                   AND checkpoint.stream = 'live:xrpl:canonical:v1'
                   AND checkpoint.halted_at IS NULL
                   AND checkpoint.scanner_stale IS FALSE
                   AND checkpoint.last_error IS NULL
                   -- One past the last ledger: the scanner may still rewind that one.
                   AND checkpoint.next_position > previous.xrpl_last_ledger_sequence + 1)
            OR EXISTS (
                SELECT 1
                  FROM public.signed_transaction_intents AS signed
                  JOIN public.chain_transactions AS landed
                    ON landed.blockchain_id = signed.blockchain_id
                   AND landed.tx_hash = signed.tx_hash
                   AND landed.state <> 'reverted'
                 WHERE signed.withdrawal_id = NEW.withdrawal_id
                   AND signed.blockchain_id = NEW.blockchain_id
                   AND signed.protocol = 'xrpl'))
     LIMIT 1;
    IF FOUND THEN
        SELECT landed.tx_hash INTO conflicting_hash
          FROM public.signed_transaction_intents AS signed
          JOIN public.chain_transactions AS landed
            ON landed.blockchain_id = signed.blockchain_id
           AND landed.tx_hash = signed.tx_hash
         WHERE signed.withdrawal_id = NEW.withdrawal_id
           AND signed.blockchain_id = NEW.blockchain_id
           AND signed.protocol = 'xrpl'
         LIMIT 1;
        IF conflicting_hash IS NOT NULL THEN
            RAISE EXCEPTION
                'withdrawal % already has signed intent % at sequence % whose transaction % is on chain; that signing consumed its sequence and paying again would pay twice',
                NEW.withdrawal_id, conflicting_intent, conflicting_sequence,
                conflicting_hash
                USING ERRCODE = '55000';
        END IF;
        RAISE EXCEPTION
            'withdrawal % already has signed intent % at sequence % whose ledger window is still open as far as this deployment has ingested; reuse that sequence, or wait until the canonical lane has read past its LastLedgerSequence',
            NEW.withdrawal_id, conflicting_intent, conflicting_sequence
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_xrpl_transaction_intent() IS
    'Rule: an XRPL payout intent signs its payout''s exact asset and amount, refuses by name a trust line or '
    'reserve that cannot carry it, and is signed again only at the same sequence or once an earlier one''s window '
    'closed and it did not land. Mechanism: re-check only, before the insert. Without it: a payout could be paid '
    'twice, or in an issuer''s currency nobody owes the customer.';

REVOKE ALL ON FUNCTION public.validate_new_xrpl_transaction_intent() FROM PUBLIC;

-- Rule: an XRPL payout intent signs its payout's exact asset and amount, refuses by name a trust line or reserve
--   that cannot carry it, and is signed again only at the same sequence or once an earlier one's window closed and
--   it did not land.
-- Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text = 'xrpl'::text)), running
--   validate_new_xrpl_transaction_intent.
-- Without it: a payout could be paid twice, or in an issuer's currency nobody owes the customer.
CREATE OR REPLACE TRIGGER signed_transaction_intents_xrpl_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW WHEN (((new.protocol)::text = 'xrpl'::text)) EXECUTE FUNCTION public.validate_new_xrpl_transaction_intent();
COMMENT ON TRIGGER signed_transaction_intents_xrpl_guard ON public.signed_transaction_intents IS
    'Rule: an XRPL payout intent signs its payout''s exact asset and amount, refuses by name a trust line or '
    'reserve that cannot carry it, and is signed again only at the same sequence or once an earlier one''s window '
    'closed and it did not land. Mechanism: re-check only: BEFORE INSERT row trigger, when (((new.protocol)::text ='
    ' ''xrpl''::text)), running validate_new_xrpl_transaction_intent. Without it: a payout could be paid twice, or '
    'in an issuer''s currency nobody owes the customer.';
