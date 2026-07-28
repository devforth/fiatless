BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 69 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 69 — a queued Bitcoin withdrawal may adopt its own landed
-- transaction.
--
-- # The state that had no exit
--
-- Bitcoin's broadcast requeues on any outcome that is not a clean acceptance,
-- and that requeue is correct on its own terms: the retry spends the SAME
-- outpoints, so the chain permits at most one of the two to confirm. What it
-- does not survive is the ORIGINAL confirming afterwards:
--
--   * canonical ingestion marks the reserved coins spent and CONSUMES the
--     reservation, because the chain took exactly those outpoints;
--   * settlement never looks, because it claims `broadcast` and `confirming`;
--   * a retry cannot re-sign, because ActiveForWithdrawalTx finds no active
--     reservation and migration 42 refuses a second intent over different coins
--     — correctly, since the first transaction's bytes are on chain.
--
-- So the recipient was paid, the project's holds stayed live against a payment
-- that had already left, and no automated route existed back. Migration 42 kept
-- it from becoming a double payment; nothing made it finishable.
--
-- # Why this arm and not a looser one
--
-- The transition table is reproduced verbatim from migration 68. Only the final
-- arm is new, and it is as narrow as the evidence:
--
--   * the hash being adopted must be one THIS withdrawal signed — it is read
--     from bitcoin_transaction_intents, whose rows migration 42 binds to the
--     withdrawal's own reservation;
--   * that same hash must be in chain_transactions, which is this deployment's
--     own ingested chain rather than anything a node asserted, and not reverted;
--   * and the intent table it reads is Bitcoin's alone, so the four other
--     outbound lanes keep exactly the transition table they have today.
--
-- It deliberately does NOT require the intent to belong to the live signing
-- generation. The whole reachable sequence is that an EARLIER attempt is the one
-- that lands: attempt 1 accepted but its response lost, attempt 2 fee-bumped and
-- refused as a mempool conflict, attempt 1 confirming. Both attempts are bound
-- to the same reservation and therefore to the same outpoints, so whichever
-- landed is the transaction this withdrawal made — and settlement already looks
-- its fee up by the landed txid rather than by the newest intent.

CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.source IS DISTINCT FROM OLD.source OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.destination_type IS DISTINCT FROM OLD.destination_type OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.destination_tag IS DISTINCT FROM OLD.destination_tag OR
       NEW.destination_memo IS DISTINCT FROM OLD.destination_memo OR
       NEW.fee_policy IS DISTINCT FROM OLD.fee_policy OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('confirmed', 'failed', 'cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed', 'cancelled')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status = 'queued' AND
         public.xrpl_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id)) OR
        -- A queued XRPL withdrawal may follow its own transaction onto the
        -- chain, and only the exact hash it signed.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.signed_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.tx_hash
                -- Migration 68's guard, reproduced. A reverted row is not a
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
                AND landed.state <> 'reverted'))
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
