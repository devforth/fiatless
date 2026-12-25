-- Rule: a Tron, Solana or XRPL payout is signed again only once nothing it signed can land; on XRPL also at the
--   sequence of an earlier send that is not on chain, since a ledger takes one transaction per sequence.
-- Mechanism: re-check only, before the insert; signed_transaction_intents_insert_guard fires first and locks the
--   payout, so two signings of it serialize.
-- Without it: a payout could be paid twice: nothing on these chains stops both of its transactions from landing.
CREATE OR REPLACE FUNCTION public.reject_second_live_send() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    live_send TEXT;
BEGIN
    SELECT previous.tx_hash
      INTO live_send
      FROM public.signed_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND (CASE WHEN previous.xrpl_account_sequence = NEW.xrpl_account_sequence THEN EXISTS (
                     SELECT 1
                       FROM public.chain_transactions AS landed
                      WHERE landed.blockchain_id = previous.blockchain_id
                        AND landed.tx_hash = previous.tx_hash
                        AND landed.state <> 'reverted')
                 ELSE public.signed_intent_may_land(previous)
            END
            -- Beside the proof: Tron's expiration has passed by the wall clock too, and no send of it is unanswered.
            OR previous.tron_expiration > clock_timestamp()
            OR (previous.protocol = 'tron' AND EXISTS (
                SELECT 1
                  FROM public.outbound_broadcast_attempts AS attempt
                 WHERE attempt.signed_transaction_intent_id = previous.id
                   AND attempt.status = 'started'))
            -- And a Solana payout is signed on a block past the earlier expiry too.
            OR previous.solana_last_valid_block_height + 32 >= NEW.solana_signed_at_block_height)
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'payout % signed transaction %, which may still land: it is not signed again until that one provably cannot',
            NEW.withdrawal_id, live_send
            USING ERRCODE = '55000', CONSTRAINT = 'earlier_send_may_land';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.reject_second_live_send() IS
    'Rule: a Tron, Solana or XRPL payout is signed again only once nothing it signed can land; on XRPL also at the '
    'sequence of an earlier send that is not on chain, since a ledger takes one transaction per sequence. Mechanism: '
    're-check only, before the insert; signed_transaction_intents_insert_guard fires first and locks the payout, so '
    'two signings of it serialize. Without it: a payout could be paid twice: nothing on these chains stops both of '
    'its transactions from landing.';

REVOKE ALL ON FUNCTION public.reject_second_live_send() FROM PUBLIC;

-- Rule: a Tron, Solana or XRPL payout is signed again only once nothing it signed can land; on XRPL also at the
--   sequence of an earlier send that is not on chain, since a ledger takes one transaction per sequence.
-- Mechanism: re-check only: BEFORE INSERT row trigger, when the protocol is tron, solana or xrpl, running
--   reject_second_live_send; its name sorts it after signed_transaction_intents_insert_guard, which locks the payout.
-- Without it: a payout could be paid twice: nothing on these chains stops both of its transactions from landing.
CREATE OR REPLACE TRIGGER signed_transaction_intents_single_send_guard BEFORE INSERT ON public.signed_transaction_intents FOR EACH ROW WHEN (new.protocol IN ('tron', 'solana', 'xrpl')) EXECUTE FUNCTION public.reject_second_live_send();
COMMENT ON TRIGGER signed_transaction_intents_single_send_guard ON public.signed_transaction_intents IS
    'Rule: a Tron, Solana or XRPL payout is signed again only once nothing it signed can land; on XRPL also at the '
    'sequence of an earlier send that is not on chain, since a ledger takes one transaction per sequence. Mechanism: '
    're-check only: BEFORE INSERT row trigger, when the protocol is tron, solana or xrpl, running '
    'reject_second_live_send; its name sorts it after signed_transaction_intents_insert_guard, which locks the '
    'payout. Without it: a payout could be paid twice: nothing on these chains stops both of its transactions from '
    'landing.';
