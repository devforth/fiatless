BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Which private addresses a webhook may reach, set by an operator through the api's audited door; registration and
-- every delivery dial read it. No row reads as blocked: public addresses only.
CREATE TABLE public.webhook_private_addresses (
    singleton boolean NOT NULL DEFAULT true,
    block_private_addresses boolean NOT NULL,
    allowlist cidr[] NOT NULL,
    CONSTRAINT webhook_private_addresses_pkey PRIMARY KEY (singleton),
    CONSTRAINT ck_webhook_private_addresses_singleton CHECK (singleton)
);

ALTER TABLE public.webhook_private_addresses OWNER TO fiatless_schema_owner;

-- The door replaces the row and never erases it; the console reads it through the door.
GRANT SELECT, INSERT, UPDATE ON public.webhook_private_addresses TO fiatless_runtime;

-- An endpoint may take plain http, the integrator's choice; http://a/ is the shortest URL registration stores.
ALTER TABLE public.webhook_endpoints
    DROP CONSTRAINT webhook_endpoints_url_check,
    ADD CONSTRAINT webhook_endpoints_url_check
        CHECK (url ~ '^https?://[^[:space:]]+$' AND length(url) >= 9 AND length(url) <= 2048);

COMMIT;
