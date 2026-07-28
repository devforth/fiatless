BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 78 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Migration 78 — a dead-lettered webhook delivery can be replayed.
--
-- # Why a replay could not be expressed at all
--
-- Two migration-29 rules, both of them correct, together made replay
-- impossible:
--
--   1. `uq_webhook_deliveries_event_endpoint UNIQUE (outbox_event_id,
--      webhook_endpoint_id)` — one event reaches one endpoint through exactly
--      one row, which is what makes fan-out idempotent;
--   2. `protect_webhook_delivery` — a row in `delivered` or `failed` can never
--      change again, which is what makes the delivery record evidence.
--
-- So a dead letter could neither be reset (rule 2) nor re-created (rule 1).
--
-- # The model this adds
--
-- A replay is a NEW delivery of the same event to the same endpoint, at the
-- next replay generation. The original failure row is left exactly as it was,
-- so the evidence of what happened survives the retry — which is the whole
-- point of keeping it immutable.
--
-- Identity becomes (outbox_event_id, webhook_endpoint_id, replay_generation).
-- Fan-out always inserts generation 0, so its ON CONFLICT DO NOTHING keeps
-- deduplicating exactly as before.
--
-- # Why replay is idempotent for free
--
-- Replaying delivery D inserts generation D.replay_generation + 1. Replaying D
-- a second time computes the same generation and conflicts with the row the
-- first call created, so the second call creates nothing and returns the
-- existing replay. Two operators clicking the same button, or one client
-- retrying a timed-out request, cannot produce two deliveries.
--
-- This also closes the "do not duplicate a delivery that already succeeded"
-- case from the other direction: if generation 1 was created and delivered,
-- replaying generation 0 again still resolves to generation 1 and delivers
-- nothing new.

ALTER TABLE public.webhook_deliveries
    ADD COLUMN replay_generation INTEGER NOT NULL DEFAULT 0
        CHECK (replay_generation >= 0),
    ADD COLUMN replayed_from_delivery_id UUID
        REFERENCES public.webhook_deliveries(id) ON DELETE RESTRICT,
    ADD COLUMN replay_requested_by VARCHAR(255),
    ADD CONSTRAINT ck_webhook_deliveries_replay CHECK (
        (replay_generation = 0 AND replayed_from_delivery_id IS NULL AND
         replay_requested_by IS NULL) OR
        (replay_generation > 0 AND replayed_from_delivery_id IS NOT NULL AND
         replay_requested_by IS NOT NULL AND btrim(replay_requested_by) <> '')
    );

ALTER TABLE public.webhook_deliveries
    DROP CONSTRAINT uq_webhook_deliveries_event_endpoint,
    ADD CONSTRAINT uq_webhook_deliveries_event_endpoint_generation
        UNIQUE (outbox_event_id, webhook_endpoint_id, replay_generation);

CREATE INDEX idx_webhook_deliveries_project_page
    ON public.webhook_deliveries(project_id, created_at DESC, id DESC);

-- The new columns are identity: a replay's provenance must never be rewritten
-- into a different lineage after the fact.
CREATE OR REPLACE FUNCTION public.protect_webhook_delivery()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'webhook deliveries cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.outbox_event_id IS DISTINCT FROM OLD.outbox_event_id OR
       NEW.webhook_endpoint_id IS DISTINCT FROM OLD.webhook_endpoint_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.replay_generation IS DISTINCT FROM OLD.replay_generation OR
       NEW.replayed_from_delivery_id IS DISTINCT FROM OLD.replayed_from_delivery_id OR
       NEW.replay_requested_by IS DISTINCT FROM OLD.replay_requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'webhook delivery identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('delivered', 'failed') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal webhook deliveries are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'webhook delivery updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'pending' AND NEW.status = 'delivering') OR
        (OLD.status = 'delivering' AND
         NEW.status IN ('pending', 'delivered', 'failed'))
    ) THEN
        RAISE EXCEPTION 'invalid webhook delivery transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'pending' AND NEW.status = 'delivering' AND (
        NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
        NEW.attempt_count <> OLD.attempt_count + 1 OR
        NEW.last_attempt_at IS NULL
    ) THEN
        RAISE EXCEPTION 'webhook delivery claim must advance its fence and attempt exactly once'
            USING ERRCODE = '40001';
    END IF;
    IF OLD.status = 'delivering' AND (
        NEW.lease_fencing_token <> OLD.lease_fencing_token OR
        NEW.attempt_count <> OLD.attempt_count
    ) THEN
        RAISE EXCEPTION 'webhook delivery result cannot rewrite its claim fence'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON COLUMN public.webhook_deliveries.replay_generation IS
    'Zero for the fan-out delivery; N for the Nth manual replay of the same event to the same endpoint.';
COMMENT ON COLUMN public.webhook_deliveries.replayed_from_delivery_id IS
    'The delivery this replay was requested from. Its own row is never modified.';

COMMIT;
