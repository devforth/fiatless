-- Rule: a payout keeps its identity, moves only along its lifecycle, ends immutable but for a confirmed one a person
--   fails that did not pay, and returns from broadcast to the queue only on its family's proof that its signed bytes
--   can never land.
-- Mechanism: re-check only, before the update.
-- Without it: a payout could be sent twice: requeued while its first transaction can still confirm.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    unchanged public.withdrawals;
    outcome_changed BOOLEAN := FALSE;
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.kind IS DISTINCT FROM OLD.kind OR
       NEW.source_wallet_id IS DISTINCT FROM OLD.source_wallet_id OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.max_fee_atomic IS DISTINCT FROM OLD.max_fee_atomic OR
       NEW.after_withdrawal_id IS DISTINCT FROM OLD.after_withdrawal_id OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.destination_type IS DISTINCT FROM OLD.destination_type OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.destination_tag IS DISTINCT FROM OLD.destination_tag OR
       NEW.fee_policy IS DISTINCT FROM OLD.fee_policy OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    -- A person fails a confirmed payout that did not pay: its transaction landed again as a failure, or a reorg took it
    -- and its bytes are dead for good.
    IF OLD.status = 'confirmed' AND OLD.kind = 'payout' AND
       NEW.status = 'failed' AND NEW.failure_code = 'failed_by_operator' THEN
        unchanged := NEW;
        unchanged.status := OLD.status;
        unchanged.failure_code := OLD.failure_code;
        unchanged.failure_message := OLD.failure_message;
        unchanged.completed_at := OLD.completed_at;
        unchanged.updated_at := OLD.updated_at;
        outcome_changed := unchanged IS NOT DISTINCT FROM OLD AND EXISTS (
            SELECT 1
              FROM public.chain_transactions AS settled_on
             WHERE settled_on.id = OLD.chain_transaction_id
               AND settled_on.blockchain_id = OLD.blockchain_id
               AND CASE settled_on.state
                   WHEN 'confirmed' THEN NOT public.withdrawal_transaction_outcome(OLD.id, settled_on.id)
                   WHEN 'reverted' THEN
                       -- Tron alone: Solana and XRPL settle only what is final, so their case is an operator's.
                       (public.signed_sends_are_provably_absent(OLD.id, OLD.blockchain_id) AND EXISTS (
                           SELECT 1
                             FROM public.signed_transaction_intents AS signed
                            WHERE signed.withdrawal_id = OLD.id
                              AND signed.protocol = 'tron')) OR EXISTS (
                           SELECT 1
                             FROM public.evm_nonce_allocations AS allocation
                            WHERE allocation.withdrawal_id = OLD.id
                              AND allocation.status = 'confirmed'
                              AND public.evm_payout_nonce_consumed_elsewhere(
                                  OLD.blockchain_id, allocation.address, allocation.nonce, OLD.tx_hash))
                   END
               -- What it charged is back in the ledger first, but for the fee of a landing that failed.
               AND NOT EXISTS (
                   WITH RECURSIVE charge AS (
                       SELECT settled.id, settled.direction
                         FROM public.ledger_postings AS settled
                        WHERE settled.withdrawal_id = OLD.id AND settled.source_type = 'withdrawal_settlement'
                          AND (settled.role <> 'network_fee' OR settled_on.state = 'reverted')
                       UNION ALL
                       SELECT reversal.id, reversal.direction
                         FROM charge JOIN public.ledger_postings AS reversal ON reversal.reverses_posting_id = charge.id
                   )
                   SELECT 1 FROM charge
                    WHERE charge.direction = 'debit' AND NOT EXISTS (
                        SELECT 1 FROM public.ledger_postings AS later WHERE later.reverses_posting_id = charge.id)));
    END IF;

    IF OLD.status IN ('confirmed', 'failed') AND NEW IS DISTINCT FROM OLD AND
       NOT outcome_changed THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    -- Only its reconciliation case, or proof another transaction took the nonce, ends an EVM payout's live nonce.
    IF OLD.status = 'signing' AND NEW.status IN ('queued', 'failed') AND EXISTS (
        SELECT 1
          FROM public.evm_nonce_allocations AS allocation
         WHERE allocation.withdrawal_id = OLD.id
           AND allocation.status IN ('allocated', 'signed', 'broadcast', 'reconciliation_required')) THEN
        RAISE EXCEPTION 'an EVM payout holding a live nonce cannot leave signing unsent: its reconciliation case ends it'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        -- An operator's approval queues a payout that waited for one; a rejection fails it.
        (OLD.status = 'needs_approval' AND NEW.status IN ('queued', 'failed')) OR
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed')) OR
        -- A reorg took the transaction an unsettled payout was linked to at inclusion: unlinked, it waits as broadcast
        -- for that transaction, or another it signed, to land.
        (OLD.status = 'confirming' AND NEW.status = 'broadcast' AND NEW.chain_transaction_id IS NULL AND EXISTS (
             SELECT 1
               FROM public.chain_transactions AS reverted
              WHERE reverted.id = OLD.chain_transaction_id
                AND reverted.blockchain_id = OLD.blockchain_id
                AND reverted.state = 'reverted')) OR
        -- Tron, Solana and XRPL can prove it; an EVM or Bitcoin send never expires.
        (OLD.status = 'broadcast' AND NEW.status = 'queued' AND
         public.signed_sends_are_provably_absent(OLD.id, OLD.blockchain_id)) OR
        -- A queued XRPL withdrawal may follow its own transaction onto the
        -- chain, and only the exact hash it signed.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.signed_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.tx_hash
                -- A reverted row is not a
                -- landing; dropping this here would silently widen the XRPL
                -- lane while adding the Bitcoin one.
                AND landed.state <> 'reverted'
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.protocol = 'xrpl'
                AND signed.tx_hash = NEW.tx_hash)) OR
        -- And so may a queued Bitcoin withdrawal, over any of its own intents:
        -- they all spend one reservation, so they name one payment.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.bitcoin_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.txid
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.txid = NEW.tx_hash
                AND landed.state <> 'reverted')) OR
        -- And over the confirmed transaction that spent its coins and paid its destination, which the spent-coins door
        -- confirms it on. With none the comparison is NULL, which would leave this whole test NULL and admit anything.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND
         COALESCE(NEW.tx_hash = public.bitcoin_payout_coin_spender(OLD.id, OLD.blockchain_id, TRUE), FALSE)) OR
        outcome_changed
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_withdrawal_identity_and_lifecycle() IS
    'Rule: a payout keeps its identity, moves only along its lifecycle, ends immutable but for a confirmed one a '
    'person fails that did not pay, and returns from broadcast to the queue only on its family''s proof that its '
    'signed bytes can never land. Mechanism: re-check only, '
    'before the update. Without it: a payout could be sent twice: requeued while its first transaction can still '
    'confirm.';

REVOKE ALL ON FUNCTION public.protect_withdrawal_identity_and_lifecycle() FROM PUBLIC;
GRANT ALL ON FUNCTION public.protect_withdrawal_identity_and_lifecycle() TO fiatless_runtime;

-- Rule: a payout keeps its identity, moves only along its lifecycle, ends immutable but for a confirmed one a person
--   fails that did not pay, and returns from broadcast to the queue only on its family's proof that its signed bytes
--   can never land.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_withdrawal_identity_and_lifecycle.
-- Without it: a payout could be sent twice: requeued while its first transaction can still confirm.
CREATE OR REPLACE TRIGGER withdrawals_identity_lifecycle_guard BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_identity_and_lifecycle();
COMMENT ON TRIGGER withdrawals_identity_lifecycle_guard ON public.withdrawals IS
    'Rule: a payout keeps its identity, moves only along its lifecycle, ends immutable but for a confirmed one a '
    'person fails that did not pay, and returns from broadcast to the queue only on its family''s proof that its '
    'signed bytes can never land. Mechanism: re-check only: '
    'BEFORE UPDATE row trigger running protect_withdrawal_identity_and_lifecycle. Without it: a payout could be '
    'sent twice: requeued while its first transaction can still confirm.';
