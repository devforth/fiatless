-- Rule: a payout's hash is its linked transaction's, a confirmed payout's transaction is confirmed (successful on
--   EVM), the transaction carries the role of the payout's kind, a confirmed payout's principal is debited, or freed
--   as paid by another transaction, and a payout fails on chain only where its transaction did.
-- Mechanism: re-check only, deferred to commit, so the debit and the end of its payout are read together.
-- Without it: a payout could read confirmed on a transaction that failed or is someone else's, or that the ledger was
--   never charged for, and one the chain paid could read failed, for the merchant to pay again.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_confirmation_ledger_link() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    linked_hash TEXT;
    linked_state text;
    linked_succeeded BOOLEAN;
    linked_namespace TEXT;
BEGIN
    IF NEW.status = 'failed' AND NEW.failure_code = 'protocol_execution_failed' AND
       public.withdrawal_transaction_outcome(NEW.id, NEW.chain_transaction_id) IS NOT FALSE THEN
        RAISE EXCEPTION 'withdrawal % failed on chain, but its transaction did not', NEW.id
            USING ERRCODE = '23514', CONSTRAINT = 'payout_failed_on_chain';
    END IF;
    IF NEW.status NOT IN ('confirming', 'confirmed') THEN
        RETURN NEW;
    END IF;

    SELECT transaction.tx_hash, transaction.state, transaction.succeeded, identity.namespace
      INTO linked_hash, linked_state, linked_succeeded, linked_namespace
      FROM public.chain_transactions transaction
      LEFT JOIN public.chain_runtime_identities identity
        ON identity.blockchain_id = transaction.blockchain_id
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND OR linked_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'withdrawal transaction hash differs from linked chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND linked_state <> 'confirmed' THEN
        RAISE EXCEPTION 'confirmed withdrawal requires a confirmed chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND linked_namespace = 'eip155' AND
       linked_succeeded IS DISTINCT FROM TRUE THEN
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
    IF NEW.kind = 'payout' AND NEW.status = 'confirmed' AND NOT EXISTS (
        SELECT 1
          FROM public.withdrawal_reservations AS hold
         WHERE hold.withdrawal_id = NEW.id
           AND hold.purpose = 'principal'
           AND (hold.status = 'consumed' OR hold.release_reason_code = 'paid_by_another_transaction')
    ) THEN
        RAISE EXCEPTION 'withdrawal % is confirmed, but the ledger was never charged its principal', NEW.id
            USING ERRCODE = '23514', CONSTRAINT = 'payout_confirmed_is_debited';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_withdrawal_confirmation_ledger_link() IS
    'Rule: a payout''s hash is its linked transaction''s, a confirmed payout''s transaction is confirmed '
    '(successful on EVM), the transaction carries the role of the payout''s kind, a confirmed payout''s principal '
    'is debited, or freed as paid by another transaction, and a payout fails on chain only where its transaction '
    'did. Mechanism: re-check only, deferred to commit, so the debit and the end of its payout are read together. '
    'Without it: a payout could read confirmed on a transaction that failed or is someone else''s, or that the '
    'ledger was never charged for, and one the chain paid could read failed, for the merchant to pay again.';

REVOKE ALL ON FUNCTION public.validate_withdrawal_confirmation_ledger_link() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_withdrawal_confirmation_ledger_link() TO fiatless_runtime;

-- Rule: a payout's hash is its linked transaction's, a confirmed payout's transaction is confirmed (successful on
--   EVM), the transaction carries the role of the payout's kind, a confirmed payout's principal is debited, or freed
--   as paid by another transaction, and a payout fails on chain only where its transaction did.
-- Mechanism: re-check only: AFTER INSERT or UPDATE OF status, chain_transaction_id, tx_hash, blockchain_id row
--   trigger, deferred to commit, running validate_withdrawal_confirmation_ledger_link.
-- Without it: a payout could read confirmed on a transaction that failed or is someone else's, or that the ledger was
--   never charged for, and one the chain paid could read failed, for the merchant to pay again.
DROP TRIGGER IF EXISTS withdrawals_confirmation_guard ON public.withdrawals;
CREATE CONSTRAINT TRIGGER withdrawals_confirmation_guard AFTER INSERT OR UPDATE OF status, chain_transaction_id, tx_hash, blockchain_id ON public.withdrawals DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_confirmation_ledger_link();
COMMENT ON TRIGGER withdrawals_confirmation_guard ON public.withdrawals IS
    'Rule: a payout''s hash is its linked transaction''s, a confirmed payout''s transaction is confirmed '
    '(successful on EVM), the transaction carries the role of the payout''s kind, a confirmed payout''s principal '
    'is debited, or freed as paid by another transaction, and a payout fails on chain only where its transaction '
    'did. Mechanism: re-check only: AFTER INSERT or UPDATE OF status, chain_transaction_id, tx_hash, blockchain_id '
    'row trigger, deferred to commit, running validate_withdrawal_confirmation_ledger_link. Without it: a payout '
    'could read confirmed on a transaction that failed or is someone else''s, or that the ledger was never charged '
    'for, and one the chain paid could read failed, for the merchant to pay again.';
