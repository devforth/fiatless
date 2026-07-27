BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 44 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 44 — XRPL outbound signed intents.
--
-- The durable outbound skeleton is already chain-neutral and already names this
-- chain: withdrawals, withdrawal_reservations, signed_transaction_intents (whose
-- protocol CHECK has admitted 'xrpl' since migration 8) and
-- outbound_broadcast_attempts all apply unchanged.
--
-- # XRPL is the best-protected of the five, and this table is why
--
--   EVM      A nonce. Two transactions at one nonce cannot both be included, so
--            re-signing at the same nonce is safe — but proving a send NEVER
--            happened means reconstructing it from account state, which is what
--            the whole reconciliation lane exists to do.
--
--   Tron     No nonce. Nothing on chain stops two signings from both landing, so
--            the database must refuse the second. In exchange, an expiration
--            inside the signed bytes makes non-inclusion definitively provable.
--
--   Bitcoin  The outpoint is the nonce and the chain enforces it, so re-signing
--            the same coins is safe — but nothing expires, so there is no
--            time-based proof of non-delivery at all.
--
--   XRPL     BOTH. Sequence is a strict per-account nonce consumed on inclusion,
--            so two transactions at one sequence are mutually exclusive exactly
--            as on EVM. AND LastLedgerSequence caps validity: once that ledger is
--            validated the transaction can never be included by anyone, which is
--            Tron's proof without Tron's clock dependence — a ledger index is not
--            a timestamp and does not drift.
--
-- So this lane gets a safe re-sign AND a definitive no-send proof. The guards
-- below encode exactly that: a second intent is admitted when it REUSES the
-- sequence (the chain will pick one), or when the previous one is provably dead
-- (its ledger has passed and no transaction carries its hash).
--
-- BOTH halves of that proof are enforced in SQL. Window closure alone says only
-- that no NEW inclusion can occur; it says nothing about one that already
-- happened, and a signing that follows a landed transaction necessarily carries
-- a different sequence — which is a second payment for one obligation.

CREATE TABLE public.xrpl_transaction_intents (
    signed_transaction_intent_id UUID PRIMARY KEY,
    withdrawal_id UUID NOT NULL,
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,

    -- The account nonce. XRPL consumes it on inclusion and rejects anything that
    -- does not match the account's current value, so this is what makes two
    -- signings mutually exclusive.
    account_sequence BIGINT NOT NULL CHECK (
        account_sequence > 0 AND account_sequence <= 4294967295
    ),
    -- The expiry, as a LEDGER INDEX rather than a time. Once a ledger at or above
    -- this index is validated, the transaction is permanently unincludable.
    last_ledger_sequence BIGINT NOT NULL CHECK (
        last_ledger_sequence > 0 AND last_ledger_sequence <= 4294967295
    ),
    -- The ledger the signer observed when it chose the window above. Recorded so
    -- the window's size is auditable after the fact rather than inferred.
    signed_at_ledger BIGINT NOT NULL CHECK (
        signed_at_ledger > 0 AND signed_at_ledger <= 4294967295
    ),

    -- XRPL classic addresses are base58 starting with 'r'. They are CASE
    -- SIGNIFICANT, so these patterns deliberately admit both cases and no
    -- lower()/upper() appears anywhere near them: folding would produce a string
    -- no valid address equals.
    source_address TEXT NOT NULL CHECK (source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'),
    destination_address TEXT NOT NULL CHECK (
        destination_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$' AND
        destination_address <> source_address
    ),
    -- A destination tag routes funds inside a hosted wallet. NULL means none;
    -- sending without one to an exchange that requires it loses the payment.
    destination_tag BIGINT CHECK (
        destination_tag IS NULL OR
        (destination_tag >= 0 AND destination_tag <= 4294967295)
    ),

    -- Drops, XRP's atomic unit: 1 XRP is 1_000_000 drops. The ceiling is the
    -- protocol's fixed total supply, which no payment can exceed.
    amount_drops BIGINT NOT NULL CHECK (
        amount_drops > 0 AND amount_drops <= 100000000000000000
    ),
    -- The fee is BURNED on XRPL, not paid to a validator. It still leaves the
    -- account, so it is held and recorded like any other network fee.
    fee_drops BIGINT NOT NULL CHECK (fee_drops > 0 AND fee_drops <= 1000000000),

    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,

    -- The window must be forward-looking and bounded. A LastLedgerSequence at or
    -- below the ledger observed at signing is already dead on arrival; one far
    -- ahead leaves a signed transaction includable for hours and makes the
    -- no-send proof unreachable in practice. XRPL closes a ledger roughly every
    -- four seconds, so 256 ledgers is about a quarter of an hour.
    CONSTRAINT ck_xrpl_transaction_intents_window CHECK (
        last_ledger_sequence > signed_at_ledger AND
        last_ledger_sequence <= signed_at_ledger + 256
    ),
    CONSTRAINT uq_xrpl_transaction_intents_identity
        UNIQUE (signed_transaction_intent_id, withdrawal_id, blockchain_id),
    CONSTRAINT fk_xrpl_transaction_intents_intent
        FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id)
        REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id)
        ON DELETE RESTRICT
);

CREATE INDEX idx_xrpl_transaction_intents_withdrawal
    ON public.xrpl_transaction_intents (withdrawal_id, last_ledger_sequence DESC);
-- Recovery scans for intents whose ledger window has closed.
CREATE INDEX idx_xrpl_transaction_intents_expiry
    ON public.xrpl_transaction_intents (last_ledger_sequence, signed_transaction_intent_id);
-- One account, one live sequence: the guard below reads this.
CREATE INDEX idx_xrpl_transaction_intents_sequence
    ON public.xrpl_transaction_intents (blockchain_id, source_address, account_sequence);

-- Signed parameters ARE the transaction.
CREATE FUNCTION public.reject_xrpl_transaction_intent_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    RAISE EXCEPTION 'XRPL transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER xrpl_transaction_intents_immutable
BEFORE UPDATE OR DELETE ON public.xrpl_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.reject_xrpl_transaction_intent_mutation();

-- ── The absence proof ──────────────────────────────────────────────────────
--
-- "The window closed" is not "the transaction never happened". A submit whose
-- outcome was never learned may be sitting in rippled's queue and can still
-- validate at any ledger up to its LastLedgerSequence, so the only durable
-- evidence that it did not land is that nothing on chain carries its hash.
--
-- Both halves are read from ingested state, never from a clock:
--
--   1. the canonical XRPL lane has INGESTED past every intent's window.
--      next_position is the next ledger to scan, so the chain is ingested
--      through next_position - 1. A freshness test ("the scanner ran recently")
--      answers a different question and would call a live transaction dead
--      whenever the scanner is merely running behind.
--   2. no chain transaction carries any of those intents' hashes. Any state
--      counts: a transaction in a validated ledger consumed its sequence
--      whether it succeeded or claimed only a fee.
--
-- Requiring at least one XRPL intent is what scopes this to this chain — a
-- withdrawal with no intent at all would satisfy both halves vacuously.
CREATE FUNCTION public.xrpl_signed_send_is_provably_absent(
    checked_withdrawal_id UUID,
    checked_blockchain_id UUID
)
RETURNS boolean
LANGUAGE sql
STABLE
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.xrpl_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.xrpl_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND NOT EXISTS (
                          SELECT 1
                            FROM public.chain_sync_checkpoints AS checkpoint
                           WHERE checkpoint.blockchain_id = intent.blockchain_id
                             AND checkpoint.stream = 'live:xrpl:canonical:v1'
                             AND checkpoint.next_position > intent.last_ledger_sequence
                      )
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                 JOIN public.chain_transactions AS landed
                   ON landed.blockchain_id = signed.blockchain_id
                  AND landed.tx_hash = signed.tx_hash
                WHERE signed.withdrawal_id = checked_withdrawal_id
                  AND signed.blockchain_id = checked_blockchain_id
                  AND signed.protocol = 'xrpl'
           );
$$;

-- An ambiguous submit parks the withdrawal in `broadcast`, where settlement can
-- still claim it by hash. Freeing it again is a re-sign at a new sequence, so
-- the database — not the worker — decides whether that is admissible, and it
-- admits it on the same proof migration 44 admits a second intent on.
--
-- This SUPERSEDES migration 6's definition of the guard. The transition table
-- is reproduced verbatim; only the final arm is new. Migration 44's rollback
-- restores migration 6's body.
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
         public.xrpl_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id))
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- ── The single-send rule ───────────────────────────────────────────────────

CREATE FUNCTION public.validate_new_xrpl_transaction_intent()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_project UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    withdrawal_asset UUID;
    asset_standard TEXT;
    conflicting_intent UUID;
    conflicting_sequence BIGINT;
    conflicting_hash TEXT;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.project_id,
           intent.blockchain_id, intent.chain_asset_id
      INTO intent_protocol, intent_withdrawal, intent_project,
           intent_blockchain, intent_asset
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'xrpl' THEN
        RAISE EXCEPTION 'XRPL transaction intent must describe an xrpl protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_project IS DISTINCT FROM NEW.project_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'XRPL transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;

    -- IOUs are not decoded by this deployment's canonical XRPL runtime, so a
    -- withdrawal of one could be signed and sent but never settled: nothing would
    -- ever observe it arriving. Native XRP only, until the decoder grows an IOU
    -- arm and the allowlist grows a binding — one change, or neither.
    SELECT withdrawal.chain_asset_id INTO withdrawal_asset
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'XRPL transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard INTO asset_standard
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;
    IF asset_standard <> 'native' THEN
        RAISE EXCEPTION 'XRPL withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- THE SINGLE-SEND RULE.
    --
    -- A previous intent for this withdrawal blocks a new signing unless one of
    -- two things is true, and XRPL is the only chain here where BOTH are
    -- available:
    --
    --   1. the new intent REUSES the same account sequence. XRPL consumes a
    --      sequence on inclusion and rejects any other transaction bearing it, so
    --      the two are mutually exclusive on chain and at most one can land. This
    --      is what makes a fee bump free.
    --
    --   2. the previous intent's ledger window has CLOSED and nothing carries its
    --      hash. Once a ledger at or above its LastLedgerSequence is validated the
    --      transaction is permanently unincludable — a proof of non-delivery that
    --      needs no clock, because a ledger index cannot drift.
    --
    -- Anything else — a different sequence while the old window is still open —
    -- is two independently includable transactions for one obligation.
    SELECT previous.signed_transaction_intent_id, previous.account_sequence
      INTO conflicting_intent, conflicting_sequence
      FROM public.xrpl_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.account_sequence IS DISTINCT FROM NEW.account_sequence
       AND previous.last_ledger_sequence >= NEW.signed_at_ledger
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % at sequence % whose ledger window is still open; reuse that sequence or wait for ledger %',
            NEW.withdrawal_id, conflicting_intent, conflicting_sequence,
            NEW.signed_at_ledger
            USING ERRCODE = '55000';
    END IF;

    -- The second half of the same rule. A closed window proves only that no NEW
    -- inclusion can occur; a transaction that ALREADY landed consumed its
    -- sequence, which is precisely why the account now reports a different one.
    -- Admitting that signing would pay the withdrawal twice, so the hash decides.
    SELECT previous.signed_transaction_intent_id, previous.account_sequence,
           landed.tx_hash
      INTO conflicting_intent, conflicting_sequence, conflicting_hash
      FROM public.xrpl_transaction_intents AS previous
      JOIN public.signed_transaction_intents AS signed
        ON signed.id = previous.signed_transaction_intent_id
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = signed.blockchain_id
       AND landed.tx_hash = signed.tx_hash
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.account_sequence IS DISTINCT FROM NEW.account_sequence
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % at sequence % whose transaction % is on chain; a second sequence would pay it twice',
            NEW.withdrawal_id, conflicting_intent, conflicting_sequence,
            conflicting_hash
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$$;

CREATE TRIGGER xrpl_transaction_intents_validate
BEFORE INSERT ON public.xrpl_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_xrpl_transaction_intent();

-- ── Role grants ────────────────────────────────────────────────────────────

GRANT SELECT, INSERT ON public.xrpl_transaction_intents TO fiatless_runtime;

-- The recovery lane calls this directly, and the lifecycle guard calls it as
-- whoever is updating the withdrawal. Both are the runtime.
GRANT EXECUTE ON FUNCTION
    public.xrpl_signed_send_is_provably_absent(UUID, UUID) TO fiatless_runtime;

-- NO fiatless_admin grant. AdminForth surfaces no XRPL intent resource, and
-- TestDatabaseRoleBoundaryMatchesAdminForthResources asserts the admin role reads
-- exactly what AdminForth exposes. Add the grant with the resource, not before.

COMMIT;
