-- Rule: a payout's hash is its linked transaction's, a confirmed payout's transaction is confirmed (successful on
--   EVM), and the transaction carries the role of the payout's kind.
-- Mechanism: re-check only, deferred to commit.
-- Without it: a payout could read confirmed on a transaction that failed or is someone else's.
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
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_withdrawal_confirmation_ledger_link() IS
    'Rule: a payout''s hash is its linked transaction''s, a confirmed payout''s transaction is confirmed '
    '(successful on EVM), and the transaction carries the role of the payout''s kind. Mechanism: re-check only, '
    'deferred to commit. Without it: a payout could read confirmed on a transaction that failed or is someone '
    'else''s.';

REVOKE ALL ON FUNCTION public.validate_withdrawal_confirmation_ledger_link() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_withdrawal_confirmation_ledger_link() TO fiatless_runtime;

-- Rule: a payout's hash is its linked transaction's, a confirmed payout's transaction is confirmed (successful on
--   EVM), and the transaction carries the role of the payout's kind.
-- Mechanism: re-check only: AFTER INSERT or UPDATE OF status, chain_transaction_id, tx_hash, blockchain_id row
--   trigger, deferred to commit, running validate_withdrawal_confirmation_ledger_link.
-- Without it: a payout could read confirmed on a transaction that failed or is someone else's.
DROP TRIGGER IF EXISTS withdrawals_confirmation_guard ON public.withdrawals;
CREATE CONSTRAINT TRIGGER withdrawals_confirmation_guard AFTER INSERT OR UPDATE OF status, chain_transaction_id, tx_hash, blockchain_id ON public.withdrawals DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_confirmation_ledger_link();
COMMENT ON TRIGGER withdrawals_confirmation_guard ON public.withdrawals IS
    'Rule: a payout''s hash is its linked transaction''s, a confirmed payout''s transaction is confirmed '
    '(successful on EVM), and the transaction carries the role of the payout''s kind. Mechanism: re-check only: '
    'AFTER INSERT or UPDATE OF status, chain_transaction_id, tx_hash, blockchain_id row trigger, deferred to '
    'commit, running validate_withdrawal_confirmation_ledger_link. Without it: a payout could read confirmed on a '
    'transaction that failed or is someone else''s.';
