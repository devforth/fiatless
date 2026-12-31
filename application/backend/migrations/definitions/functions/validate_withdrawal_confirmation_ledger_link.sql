-- Rule: a payout, sweep or top-up is linked to and confirmed on a transaction it signed, one confirmed on chain, in its
--   kind's role, with a payout's principal debited; a payout also on another that paid it, once nothing it signed can
--   land and it holds nothing. It ends as failed only where its own transaction failed on chain or nothing it signed can
--   land.
-- Mechanism: re-check only, deferred to commit, so the debit, the proof and the end of its payout are read together.
-- Without it: a payout could read confirmed on a transaction that failed or is someone else's, or that the ledger was
--   never charged for, and one whose money can still leave could read failed, for the merchant to pay again.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_confirmation_ledger_link() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    linked public.chain_transactions;
    own BOOLEAN;
BEGIN
    IF NEW.status NOT IN ('confirming', 'confirmed', 'failed') THEN
        RETURN NEW;
    END IF;
    SELECT * INTO linked
      FROM public.chain_transactions AS transaction
     WHERE transaction.blockchain_id = NEW.blockchain_id AND transaction.tx_hash = NEW.tx_hash;
    own := EXISTS (
        SELECT 1 FROM public.signed_transaction_intents AS signed
         WHERE signed.withdrawal_id = NEW.id AND signed.blockchain_id = NEW.blockchain_id
           AND signed.tx_hash = NEW.tx_hash);

    IF NEW.status = 'failed' THEN
        IF own AND linked.id = NEW.chain_transaction_id AND linked.state = 'confirmed' AND
           public.withdrawal_transaction_outcome(NEW.id, linked.id) IS FALSE THEN
            RETURN NEW;
        END IF;
        IF NEW.failure_code = 'protocol_execution_failed' THEN
            RAISE EXCEPTION 'withdrawal % failed on chain, but no transaction it signed did', NEW.id
                USING ERRCODE = '23514', CONSTRAINT = 'payout_failed_on_chain';
        END IF;
        -- Bitcoin's coins are dead too when the spend that took them paid it.
        IF NOT public.payout_can_land_no_more(NEW.id) OR
           public.bitcoin_payout_coin_spender(NEW.id, NEW.blockchain_id, TRUE) IS NOT NULL THEN
            RAISE EXCEPTION 'withdrawal % is failed, but a transaction it signed may still land or another paid it', NEW.id
                USING ERRCODE = '23514', CONSTRAINT = 'failed_payout_can_land_no_more';
        END IF;
        RETURN NEW;
    END IF;

    IF linked.id IS DISTINCT FROM NEW.chain_transaction_id THEN
        RAISE EXCEPTION 'withdrawal transaction hash differs from linked chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND linked.state <> 'confirmed' THEN
        RAISE EXCEPTION 'confirmed withdrawal requires a confirmed chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND linked.succeeded IS DISTINCT FROM TRUE AND EXISTS (
        SELECT 1 FROM public.chain_runtime_identities AS identity
         WHERE identity.blockchain_id = NEW.blockchain_id AND identity.namespace = 'eip155') THEN
        RAISE EXCEPTION 'confirmed EVM withdrawal requires a successful receipt outcome'
            USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM public.ledger_chain_transaction_roles visibility
         WHERE visibility.chain_transaction_id = NEW.chain_transaction_id
           AND visibility.blockchain_id = NEW.blockchain_id
           AND visibility.role = CASE WHEN NEW.kind = 'payout' THEN 'withdrawal' ELSE 'sweep' END
    ) THEN
        RAISE EXCEPTION 'withdrawal transaction has no visibility row with the % role',
            CASE WHEN NEW.kind = 'payout' THEN 'withdrawal' ELSE 'sweep' END
            USING ERRCODE = '23514', CONSTRAINT = 'withdrawal_seen_in_its_kinds_role';
    END IF;
    IF NOT own AND NOT (public.payout_can_land_no_more(NEW.id) AND public.payout_is_paid_by(NEW.id, linked.id)) THEN
        RAISE EXCEPTION 'withdrawal % did not sign transaction %, and it did not pay it', NEW.id, NEW.tx_hash
            USING ERRCODE = '23514', CONSTRAINT = 'payout_ends_on_its_own_transaction';
    END IF;
    IF NEW.kind = 'payout' AND NEW.status = 'confirmed' AND own <> EXISTS (
        SELECT 1
          FROM public.withdrawal_reservations AS hold
         WHERE hold.withdrawal_id = NEW.id
           AND CASE WHEN own THEN hold.purpose = 'principal' AND hold.status = 'consumed' ELSE hold.status = 'active' END
    ) THEN
        RAISE EXCEPTION 'withdrawal % is confirmed, but the ledger was never charged its principal', NEW.id
            USING ERRCODE = '23514', CONSTRAINT = 'payout_confirmed_is_debited';
    END IF;
    RETURN NEW;
END;
$$;

DROP TRIGGER IF EXISTS withdrawals_confirmation_guard ON public.withdrawals;
CREATE CONSTRAINT TRIGGER withdrawals_confirmation_guard AFTER INSERT OR UPDATE OF status, chain_transaction_id, tx_hash, blockchain_id ON public.withdrawals DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_confirmation_ledger_link();
