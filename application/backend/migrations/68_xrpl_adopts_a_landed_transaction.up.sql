BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 68 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 68 — a queued XRPL withdrawal may adopt its own landed transaction.
--
-- # The state that had no exit
--
-- A rejected submit requeues, and rippled's rejection can be about a DIFFERENT
-- copy of the transaction — the duplicate it saw second — while the first is
-- landing. The requeue is committed by then, so the row sits in `queued` with a
-- validated transaction on chain, and every route out of that state is closed:
--
--   * signing is refused, because migration 44's single-send rule sees a second
--     sequence over a landed transaction and refuses it — correctly;
--   * settlement never looks, because it claims `broadcast` and `confirming`;
--   * the recovery lane cannot free it, because absence can never be proven of a
--     transaction that is on chain;
--   * the generic reaper skips it, because it has a signed intent.
--
-- So the customer's balance stayed held against a payment that had already left,
-- permanently, and the transaction had no withdrawal attached to it.
--
-- # Why this arm and not a looser one
--
-- The transition table is otherwise reproduced verbatim from migration 65, which
-- reproduced migration 44, which superseded migration 6. Only the final arm is
-- new, and it is as narrow as the evidence:
--
--   * the hash being adopted must be one THIS withdrawal signed — not merely
--     some transaction of the right shape;
--   * that same hash must be in chain_transactions, which is this deployment's
--     own ingested chain rather than anything a node asserted;
--   * and it is scoped to protocol 'xrpl', so the four other outbound lanes keep
--     exactly the transition table they have today.
--
-- It cannot contradict the absence proof beside it. Both read the same join, so
-- "a hash of this withdrawal is on chain" and xrpl_signed_send_is_provably_absent
-- are mutually exclusive by construction: adoption and requeue can never both be
-- admissible for one row.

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
                -- A reverted row is not a landing. On XRPL it should be
                -- unreachable at all -- a validated ledger is final, which is
                -- why this lane never rewinds one -- so if the scanner ever
                -- writes it, the honest answer is that the operator must look,
                -- not that the withdrawal quietly follows a transaction that
                -- is no longer on the chain.
                AND landed.state <> 'reverted'
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.protocol = 'xrpl'
                AND signed.tx_hash = NEW.tx_hash))
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
