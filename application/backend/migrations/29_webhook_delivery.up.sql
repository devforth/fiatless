BEGIN;
SET LOCAL search_path = pg_catalog, public;

-- Migration 29 — signed webhook delivery.
--
-- outbox_events already records every durable event workers emit, but nothing
-- consumes it: integrators must poll. This migration adds the destinations and
-- the per-destination delivery ledger so one event can be delivered to several
-- endpoints independently, retried with bounded backoff, and dead-lettered
-- without ever losing the record of what happened.
--
-- No signing secret is stored. A secret is derived deterministically from the
-- deployment signing key plus the endpoint identity and version, so the
-- database holds no credential that could be exfiltrated, and rotation is a
-- version bump rather than a stored-secret rewrite.

CREATE TABLE public.webhook_endpoints (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE RESTRICT,
    url TEXT NOT NULL CHECK (
        url ~ '^https://[^[:space:]]+$' AND length(url) BETWEEN 12 AND 2048
    ),
    description VARCHAR(255) CHECK (description IS NULL OR btrim(description) <> ''),
    -- Rotating the signing secret is a version bump; the secret itself is never
    -- persisted and is derived from the deployment key at signing time.
    secret_version INTEGER NOT NULL DEFAULT 1 CHECK (secret_version > 0),
    status VARCHAR(16) NOT NULL DEFAULT 'active'
        CHECK (status IN ('active', 'disabled')),
    disabled_reason_code VARCHAR(100),
    created_by VARCHAR(255) NOT NULL CHECK (btrim(created_by) <> ''),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_webhook_endpoints_project_url UNIQUE (project_id, url),
    CONSTRAINT uq_webhook_endpoints_identity UNIQUE (id, project_id),
    CONSTRAINT ck_webhook_endpoints_disabled CHECK (
        (status = 'active' AND disabled_reason_code IS NULL) OR
        (status = 'disabled' AND disabled_reason_code IS NOT NULL AND
         btrim(disabled_reason_code) <> '')
    ),
    CONSTRAINT ck_webhook_endpoints_updated CHECK (updated_at >= created_at)
);

CREATE INDEX idx_webhook_endpoints_project_active
    ON public.webhook_endpoints(project_id, id)
    WHERE status = 'active';

-- Identity is immutable; only delivery configuration may change.
CREATE FUNCTION public.protect_webhook_endpoint()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'webhook endpoints cannot be deleted; disable them instead'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.url IS DISTINCT FROM OLD.url OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'webhook endpoint identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.secret_version < OLD.secret_version THEN
        RAISE EXCEPTION 'webhook endpoint secret version cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'webhook endpoint updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER webhook_endpoints_identity_guard
BEFORE UPDATE OR DELETE ON public.webhook_endpoints
FOR EACH ROW EXECUTE FUNCTION public.protect_webhook_endpoint();

-- One row per (event, endpoint): fan-out is durable, so a slow or broken
-- endpoint can never delay or drop delivery to a healthy one.
CREATE TABLE public.webhook_deliveries (
    id UUID PRIMARY KEY,
    outbox_event_id UUID NOT NULL
        REFERENCES public.outbox_events(id) ON DELETE RESTRICT,
    webhook_endpoint_id UUID NOT NULL,
    project_id UUID NOT NULL,
    status VARCHAR(16) NOT NULL DEFAULT 'pending' CHECK (
        status IN ('pending', 'delivering', 'delivered', 'failed')
    ),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts INTEGER NOT NULL DEFAULT 12 CHECK (max_attempts > 0),
    next_attempt_at TIMESTAMPTZ(6),
    lease_owner VARCHAR(255),
    lease_acquired_at TIMESTAMPTZ(6),
    lease_expires_at TIMESTAMPTZ(6),
    lease_fencing_token BIGINT NOT NULL DEFAULT 0
        CHECK (lease_fencing_token >= 0),
    last_attempt_at TIMESTAMPTZ(6),
    -- Response detail is deliberately coarse: a status code and a bounded safe
    -- code. Endpoint bodies are never stored.
    last_status_code INTEGER CHECK (
        last_status_code IS NULL OR last_status_code BETWEEN 100 AND 599
    ),
    last_error_code VARCHAR(100) CHECK (
        last_error_code IS NULL OR last_error_code ~ '^[a-z][a-z0-9_]{0,99}$'
    ),
    delivered_at TIMESTAMPTZ(6),
    terminal_at TIMESTAMPTZ(6),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_webhook_deliveries_event_endpoint
        UNIQUE (outbox_event_id, webhook_endpoint_id),
    CONSTRAINT fk_webhook_deliveries_endpoint
        FOREIGN KEY (webhook_endpoint_id, project_id)
        REFERENCES public.webhook_endpoints(id, project_id) ON DELETE RESTRICT,
    CONSTRAINT ck_webhook_deliveries_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_webhook_deliveries_queue CHECK (
        (status = 'pending' AND next_attempt_at IS NOT NULL) OR
        (status <> 'pending' AND
         (status = 'delivering' OR next_attempt_at IS NULL))
    ),
    CONSTRAINT ck_webhook_deliveries_lease CHECK (
        (
            status = 'delivering' AND
            lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND
            lease_acquired_at IS NOT NULL AND lease_expires_at IS NOT NULL AND
            lease_expires_at > lease_acquired_at AND
            lease_fencing_token > 0 AND attempt_count > 0
        ) OR (
            status <> 'delivering' AND
            lease_owner IS NULL AND lease_acquired_at IS NULL AND
            lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_webhook_deliveries_result CHECK (
        (status = 'delivered' AND delivered_at IS NOT NULL AND
         terminal_at IS NOT NULL AND last_status_code IS NOT NULL) OR
        (status = 'failed' AND delivered_at IS NULL AND terminal_at IS NOT NULL) OR
        (status IN ('pending', 'delivering') AND
         delivered_at IS NULL AND terminal_at IS NULL)
    ),
    CONSTRAINT ck_webhook_deliveries_updated CHECK (updated_at >= created_at)
);

CREATE INDEX idx_webhook_deliveries_ready
    ON public.webhook_deliveries(next_attempt_at, created_at, id)
    WHERE status = 'pending';
CREATE INDEX idx_webhook_deliveries_expired_lease
    ON public.webhook_deliveries(lease_expires_at, id)
    WHERE status = 'delivering';
CREATE INDEX idx_webhook_deliveries_event
    ON public.webhook_deliveries(outbox_event_id);

-- Delivery evidence is append-only in spirit: identity never changes, terminal
-- rows never change again, and a claim must advance both the fence and the
-- attempt exactly once so two replicas cannot deliver the same attempt.
CREATE FUNCTION public.protect_webhook_delivery()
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

CREATE TRIGGER webhook_deliveries_identity_guard
BEFORE UPDATE OR DELETE ON public.webhook_deliveries
FOR EACH ROW EXECUTE FUNCTION public.protect_webhook_delivery();

-- A delivery may only be created for an active endpoint of the same project as
-- the event it carries, so cross-project leakage is impossible by construction.
CREATE FUNCTION public.validate_new_webhook_delivery()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    event_project UUID;
    endpoint_status TEXT;
BEGIN
    IF NEW.status <> 'pending' OR NEW.attempt_count <> 0 OR
       NEW.next_attempt_at IS NULL OR NEW.lease_owner IS NOT NULL OR
       NEW.lease_fencing_token <> 0 OR NEW.delivered_at IS NOT NULL OR
       NEW.terminal_at IS NOT NULL THEN
        RAISE EXCEPTION 'new webhook delivery must start pending and unclaimed'
            USING ERRCODE = '23514';
    END IF;
    SELECT project_id INTO event_project
      FROM public.outbox_events WHERE id = NEW.outbox_event_id;
    IF NOT FOUND OR event_project IS DISTINCT FROM NEW.project_id THEN
        RAISE EXCEPTION 'webhook delivery must belong to its event project'
            USING ERRCODE = '23514';
    END IF;
    SELECT status INTO endpoint_status
      FROM public.webhook_endpoints
     WHERE id = NEW.webhook_endpoint_id AND project_id = NEW.project_id;
    IF NOT FOUND OR endpoint_status <> 'active' THEN
        RAISE EXCEPTION 'webhook delivery requires an active endpoint of the same project'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER webhook_deliveries_insert_guard
BEFORE INSERT ON public.webhook_deliveries
FOR EACH ROW EXECUTE FUNCTION public.validate_new_webhook_delivery();

GRANT SELECT, INSERT, UPDATE ON TABLE
    public.webhook_endpoints,
    public.webhook_deliveries
TO fiatless_runtime;

COMMIT;
