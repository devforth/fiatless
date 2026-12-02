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

-- Whether a network's bound treasury had activity on chain before Fiatless bound it, read once a binding: at the
-- scanner's position when the api first saw the binding, so its own later sends never count. A warning, never a gate.
CREATE TABLE public.treasury_freshness (
    blockchain_id uuid NOT NULL,
    main_address character varying(255) NOT NULL,
    floor_position bigint NOT NULL,
    used_before boolean,
    finding text,
    checked_at timestamp with time zone,
    created_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT treasury_freshness_pkey PRIMARY KEY (blockchain_id),
    CONSTRAINT treasury_freshness_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id),
    CONSTRAINT ck_treasury_freshness_floor CHECK (floor_position >= 0),
    CONSTRAINT ck_treasury_freshness_verdict CHECK (
        (used_before IS NULL AND finding IS NULL AND checked_at IS NULL)
        OR (used_before IS FALSE AND finding IS NULL AND checked_at IS NOT NULL)
        OR (used_before IS TRUE AND COALESCE(btrim(finding), '') <> '' AND checked_at IS NOT NULL))
);
ALTER TABLE public.treasury_freshness OWNER TO fiatless_schema_owner;
GRANT SELECT, INSERT, UPDATE ON public.treasury_freshness TO fiatless_runtime;

COMMIT;
