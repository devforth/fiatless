-- Rule: a settlement ruling names a refused payout's own landed transaction and its audit event, and decides only a
--   short or unclear transfer.
-- Mechanism: re-check only, before the insert.
-- Without it: an operator ruling could settle a payout the chain already settles, or on another payout's
--   transaction.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_settlement_ruling() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
          FROM public.withdrawals AS withdrawal
          JOIN public.chain_transactions AS landed
            ON landed.id = NEW.chain_transaction_id
           AND landed.blockchain_id = withdrawal.blockchain_id
          JOIN public.audit_events AS audit
            ON audit.id = NEW.audit_event_id
           AND audit.action = 'withdrawal.settlement_ruled'
           AND audit.target_id = withdrawal.id::text
         WHERE withdrawal.id = NEW.withdrawal_id
           AND withdrawal.blockchain_id = NEW.blockchain_id
           AND ((withdrawal.status IN ('broadcast', 'confirming') AND
                 withdrawal.last_error = 'settlement_refused' AND
                 landed.state = 'confirmed') OR
                (withdrawal.status = 'failed' AND landed.state <> 'reverted' AND EXISTS (
                    SELECT 1
                      FROM public.outbound_canonical_reorg_cases AS reorg
                     WHERE reorg.withdrawal_id = withdrawal.id
                       AND reorg.chain_transaction_id = landed.id
                       AND reorg.status <> 'resolved')))
           AND (EXISTS (
                    SELECT 1
                      FROM public.signed_transaction_intents AS signed
                     WHERE signed.withdrawal_id = withdrawal.id
                       AND signed.blockchain_id = withdrawal.blockchain_id
                       AND signed.tx_hash = landed.tx_hash)
                OR EXISTS (
                    SELECT 1
                      FROM public.bitcoin_transaction_intents AS signed
                     WHERE signed.withdrawal_id = withdrawal.id
                       AND signed.blockchain_id = withdrawal.blockchain_id
                       AND signed.txid = landed.tx_hash))
    ) THEN
        RAISE EXCEPTION 'a settlement ruling needs a refused payout''s own landed transaction and its audit event'
            USING ERRCODE = '23514';
    END IF;
    IF COALESCE(public.withdrawal_transfer_movement(NEW.withdrawal_id, NEW.chain_transaction_id), 'none')
       NOT IN ('short', 'unclear') THEN
        RAISE EXCEPTION 'the chain settles this payout by itself; a ruling decides only a short or unclear transfer'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_withdrawal_settlement_ruling() IS
    'Rule: a settlement ruling names a refused payout''s own landed transaction and its audit event, and decides '
    'only a short or unclear transfer. Mechanism: re-check only, before the insert. Without it: an operator ruling '
    'could settle a payout the chain already settles, or on another payout''s transaction.';

REVOKE ALL ON FUNCTION public.validate_withdrawal_settlement_ruling() FROM PUBLIC;

-- Rule: a settlement ruling names a refused payout's own landed transaction and its audit event, and decides only a
--   short or unclear transfer.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_withdrawal_settlement_ruling.
-- Without it: an operator ruling could settle a payout the chain already settles, or on another payout's
--   transaction.
CREATE OR REPLACE TRIGGER withdrawal_settlement_rulings_guard BEFORE INSERT ON public.withdrawal_settlement_rulings FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_settlement_ruling();
COMMENT ON TRIGGER withdrawal_settlement_rulings_guard ON public.withdrawal_settlement_rulings IS
    'Rule: a settlement ruling names a refused payout''s own landed transaction and its audit event, and decides '
    'only a short or unclear transfer. Mechanism: re-check only: BEFORE INSERT row trigger running '
    'validate_withdrawal_settlement_ruling. Without it: an operator ruling could settle a payout the chain already '
    'settles, or on another payout''s transaction.';
