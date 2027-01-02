-- Rule: a payout keeps its identity, moves only along its lifecycle, ends immutable but for a confirmed one a person
--   fails that did not pay, and returns from broadcast to the queue, or to approval while a recovery is open, only on
--   its family's proof that its signed bytes can never land.
-- Mechanism: re-check only, before the update.
-- Without it: a payout could be sent twice: requeued while its first transaction can still confirm.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    unchanged public.withdrawals;
    outcome_changed BOOLEAN := FALSE;
    -- To approval, or there for a new reason: only the accept of a recovery does it.
    sent_to_approval BOOLEAN := NEW.status = 'needs_approval' AND
        (NEW.status, NEW.approval_reason) IS DISTINCT FROM (OLD.status, OLD.approval_reason);
BEGIN
    IF (NEW.id, NEW.blockchain_id, NEW.chain_asset_id, NEW.kind, NEW.source_wallet_id, NEW.source_address,
        NEW.max_fee_atomic, NEW.after_withdrawal_id, NEW.amount, NEW.destination_type, NEW.destination_address,
        NEW.destination_tag, NEW.fee_policy, NEW.requested_by, NEW.created_at, NEW.external_id,
        NEW.usd_value, NEW.new_destination, NEW.payment_hold_id)
       IS DISTINCT FROM
       (OLD.id, OLD.blockchain_id, OLD.chain_asset_id, OLD.kind, OLD.source_wallet_id, OLD.source_address,
        OLD.max_fee_atomic, OLD.after_withdrawal_id, OLD.amount, OLD.destination_type, OLD.destination_address,
        OLD.destination_tag, OLD.fee_policy, OLD.requested_by, OLD.created_at, OLD.external_id,
        OLD.usd_value, OLD.new_destination, OLD.payment_hold_id) OR
       (NEW.approval_reason IS DISTINCT FROM OLD.approval_reason AND NOT sent_to_approval) THEN
        RAISE EXCEPTION 'withdrawal command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    -- A payout that signed on EVM or Bitcoin is never signed again, so approving it would do nothing.
    IF sent_to_approval AND (public.recovery_hold_open() AND (
           OLD.status = 'needs_approval' OR
           (OLD.status IN ('queued', 'broadcast') OR
            OLD.status = 'signing' AND OLD.lease_expires_at <= clock_timestamp()) AND
           (public.signed_sends_are_provably_absent(OLD.id, OLD.blockchain_id) OR NOT EXISTS (
                SELECT 1 FROM public.signed_transaction_intents AS signed WHERE signed.withdrawal_id = OLD.id))
       )) IS NOT TRUE THEN
        RAISE EXCEPTION 'only an open recovery sends a payout to approval, and only one whose claim ended and whose signed bytes can never land: % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    -- A person fails a confirmed payout that did not pay: its transaction landed again as a failure, or a reorg took it
    -- and its bytes are dead for good. One it did not sign is, on EVM alone, once the treasury sent it and another
    -- transaction took its nonce, and nothing the payout signed can land either.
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
                              AND signed.tx_hash = OLD.tx_hash
                              AND signed.protocol = 'tron')) OR EXISTS (
                           SELECT 1
                             FROM public.evm_nonce_allocations AS allocation
                            WHERE allocation.withdrawal_id = OLD.id
                              AND allocation.status = 'confirmed'
                              AND public.evm_payout_nonce_consumed_elsewhere(
                                  OLD.blockchain_id, allocation.address, allocation.nonce, OLD.tx_hash))
                       OR (public.payout_can_land_no_more(OLD.id) AND EXISTS (
                           SELECT 1
                             FROM public.chain_signer_bindings AS signer
                            WHERE signer.blockchain_id = OLD.blockchain_id
                              AND lower(signer.main_address) = settled_on.sender_address
                              AND public.evm_payout_nonce_consumed_elsewhere(OLD.blockchain_id, settled_on.sender_address,
                                  (settled_on.metadata ->> 'nonce')::numeric, settled_on.tx_hash)))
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
        sent_to_approval OR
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
        -- And one nothing signed can pay any more, over the transaction that paid it, on which a person confirms it.
        (OLD.status IN ('needs_approval', 'queued') AND NEW.status = 'broadcast' AND
         public.payout_can_land_no_more(OLD.id) AND EXISTS (
             SELECT 1
               FROM public.chain_transactions AS paying
              WHERE paying.blockchain_id = OLD.blockchain_id
                AND paying.tx_hash = NEW.tx_hash
                AND public.payout_is_paid_by(OLD.id, paying.id))) OR
        outcome_changed
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE TRIGGER withdrawals_identity_lifecycle_guard BEFORE UPDATE ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_identity_and_lifecycle();
