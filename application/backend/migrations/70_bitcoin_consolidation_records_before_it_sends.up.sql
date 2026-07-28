BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 70 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 70 — a Bitcoin consolidation records what it is about to send,
-- before it sends it.
--
-- # The gap
--
-- SweepNext broadcast and only then marked the run `broadcast`. The run's intent
-- recorded the transaction's SHAPE — its coins, its outputs, its txid — but not
-- its bytes, and nothing recorded that a send had been attempted at all. So a
-- crash or an ambiguous reply, followed by the transaction confirming, left:
--
--   * the run in `signing`, which LinkSweepTransaction and SettleSweep both
--     refuse to look at;
--   * the reservation `consumed` by canonical ingestion, because the chain took
--     exactly those outpoints — after which validate_new_bitcoin_sweep_intent
--     refuses to sign anything else over them, correctly;
--   * and therefore no treasury ownership link, ever.
--
-- The last one is the money. The confirmation worker materialises a
-- transaction's effects exactly once and admits the treasury credit only if a
-- link already names that address; without it the depositors' addresses are
-- debited and nothing is credited back. A consolidation that lands unrecorded
-- silently shortens the project's ledger by the entire swept amount.
--
-- Two things fix it, and both are here: the exact bytes, so a stranded send can
-- be RE-sent rather than re-signed, and a fenced attempt, so "we signed" and "we
-- sent and never learned the answer" are different durable states.

-- ── 1. The exact bytes ─────────────────────────────────────────────────────
--
-- Nullable columns with a NOT VALID check rather than NOT NULL, deliberately.
-- NOT NULL would fail the migration outright on any database that already holds
-- a sweep intent, and a deploy that stops on the first row is a worse outcome
-- than one pre-existing row without bytes. NOT VALID still enforces every INSERT
-- and UPDATE from here on, which is every row this code can write.
--
-- The digest is not merely recorded, it is CONSTRAINED to be the digest of the
-- bytes beside it. Storing both and checking neither would let a rebroadcast
-- verify a transaction against a hash that was never computed from it.

ALTER TABLE public.bitcoin_sweep_intents
    ADD COLUMN signed_transaction_bytes BYTEA,
    ADD COLUMN signed_transaction_sha256 BYTEA;

ALTER TABLE public.bitcoin_sweep_intents
    ADD CONSTRAINT ck_bitcoin_sweep_intents_exact_bytes CHECK (
        signed_transaction_bytes IS NOT NULL AND
        octet_length(signed_transaction_bytes) BETWEEN 1 AND 1048576 AND
        signed_transaction_sha256 IS NOT NULL AND
        octet_length(signed_transaction_sha256) = 32 AND
        signed_transaction_sha256 = sha256(signed_transaction_bytes)
    ) NOT VALID;

COMMENT ON COLUMN public.bitcoin_sweep_intents.signed_transaction_bytes IS
    'Immutable signed consolidation wire bytes persisted before broadcast; never log or return this column.';

-- ── 2. The fenced attempt ──────────────────────────────────────────────────
--
-- Modelled on outbound_broadcast_attempts (migration 8), which cannot be reused
-- as it stands: every row there names a withdrawal, and a consolidation has
-- none.
--
-- One attempt per intent, and that is the fence. A second send needs a second
-- intent, a second intent needs a second signing, and a signing is only
-- admitted while the run holds a live `signing` lease at the fencing token the
-- attempt carries. Re-sending the SAME bytes completes the attempt that already
-- exists rather than opening another — the same rule the withdrawal lane
-- follows, for the same reason: those bytes are one transaction, and the chain
-- will include it at most once.

CREATE TABLE public.bitcoin_sweep_broadcast_attempts (
    id UUID PRIMARY KEY,
    run_id UUID NOT NULL REFERENCES public.bitcoin_sweep_runs(id) ON DELETE RESTRICT,
    sweep_intent_id UUID NOT NULL
        REFERENCES public.bitcoin_sweep_intents(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,

    attempt_token UUID NOT NULL UNIQUE,
    -- The run's lease at the moment the bytes were signed. A worker whose lease
    -- has been superseded cannot open an attempt, and cannot close one either.
    run_fencing_token BIGINT NOT NULL CHECK (run_fencing_token > 0),

    provider VARCHAR(100) NOT NULL CHECK (btrim(provider) <> ''),
    worker_id VARCHAR(255) NOT NULL CHECK (btrim(worker_id) <> ''),
    status VARCHAR(16) NOT NULL DEFAULT 'started'
        CHECK (status IN ('started', 'accepted', 'rejected', 'ambiguous')),
    provider_reference TEXT,
    safe_error_code VARCHAR(100),

    started_at TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp(),
    completed_at TIMESTAMPTZ(6),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp(),
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp(),

    CONSTRAINT uq_bitcoin_sweep_broadcast_attempts_intent UNIQUE (sweep_intent_id),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_result CHECK (
        (
            status = 'started' AND completed_at IS NULL AND
            provider_reference IS NULL AND safe_error_code IS NULL
        ) OR (
            status = 'accepted' AND completed_at IS NOT NULL AND
            provider_reference IS NOT NULL AND btrim(provider_reference) <> '' AND
            safe_error_code IS NULL
        ) OR (
            status IN ('rejected', 'ambiguous') AND completed_at IS NOT NULL AND
            safe_error_code IS NOT NULL AND btrim(safe_error_code) <> ''
        )
    ),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_completed
        CHECK (completed_at IS NULL OR completed_at >= started_at),
    CONSTRAINT ck_bitcoin_sweep_broadcast_attempts_updated
        CHECK (updated_at >= created_at)
);

-- The recovery lane's whole read: which sends were opened and never closed.
CREATE INDEX idx_bitcoin_sweep_broadcast_attempts_started
    ON public.bitcoin_sweep_broadcast_attempts (started_at, id)
    WHERE status = 'started';

CREATE FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    run_status TEXT;
    run_fence BIGINT;
    run_owner TEXT;
    run_blockchain UUID;
    intent_run UUID;
    intent_bytes BYTEA;
BEGIN
    IF NEW.status <> 'started' OR NEW.completed_at IS NOT NULL THEN
        RAISE EXCEPTION 'a new Bitcoin sweep broadcast attempt must start open'
            USING ERRCODE = '23514';
    END IF;

    SELECT status, lease_fencing_token, lease_owner, blockchain_id
      INTO run_status, run_fence, run_owner, run_blockchain
      FROM public.bitcoin_sweep_runs
     WHERE id = NEW.run_id
     FOR UPDATE;
    IF NOT FOUND OR run_status <> 'signing' OR
       run_fence IS DISTINCT FROM NEW.run_fencing_token OR
       run_owner IS DISTINCT FROM NEW.worker_id OR
       run_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt was created by a stale or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT run_id, signed_transaction_bytes
      INTO intent_run, intent_bytes
      FROM public.bitcoin_sweep_intents
     WHERE id = NEW.sweep_intent_id;
    IF NOT FOUND OR intent_run IS DISTINCT FROM NEW.run_id THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt names an intent of another run'
            USING ERRCODE = '23514';
    END IF;
    -- THE POINT OF THE ORDERING. An attempt says "these bytes were handed to a
    -- node". Opening one over an intent that never persisted its bytes would
    -- record a send nothing could ever reproduce, which is the state this
    -- migration exists to make unrepresentable.
    IF intent_bytes IS NULL THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt requires its intent''s exact signed bytes'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER bitcoin_sweep_broadcast_attempts_insert_guard
BEFORE INSERT ON public.bitcoin_sweep_broadcast_attempts
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_bitcoin_sweep_broadcast_attempt();

CREATE FUNCTION public.protect_bitcoin_sweep_broadcast_attempt()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.run_id IS DISTINCT FROM OLD.run_id OR
       NEW.sweep_intent_id IS DISTINCT FROM OLD.sweep_intent_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.attempt_token IS DISTINCT FROM OLD.attempt_token OR
       NEW.run_fencing_token IS DISTINCT FROM OLD.run_fencing_token OR
       NEW.provider IS DISTINCT FROM OLD.provider OR
       NEW.worker_id IS DISTINCT FROM OLD.worker_id OR
       NEW.started_at IS DISTINCT FROM OLD.started_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'Bitcoin sweep broadcast attempt identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'started' AND NEW.status IN ('accepted', 'rejected', 'ambiguous')
    ) THEN
        RAISE EXCEPTION 'invalid Bitcoin sweep broadcast attempt status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER bitcoin_sweep_broadcast_attempts_identity_guard
BEFORE UPDATE OR DELETE ON public.bitcoin_sweep_broadcast_attempts
FOR EACH ROW
EXECUTE FUNCTION public.protect_bitcoin_sweep_broadcast_attempt();

COMMENT ON TABLE public.bitcoin_sweep_broadcast_attempts IS
    'One fenced consolidation send per signed intent, opened before the bytes reach a node so a crash is recoverable by exact evidence.';

GRANT SELECT, INSERT, UPDATE
    ON public.bitcoin_sweep_broadcast_attempts TO fiatless_runtime;

COMMIT;
