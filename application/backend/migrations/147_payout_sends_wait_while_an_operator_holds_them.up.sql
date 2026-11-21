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

-- An operator's hold on new payout sends, for a planned backup or a drill: requests still queue, no lane claims one.
CREATE TABLE public.payout_send_holds (
    singleton boolean NOT NULL DEFAULT true,
    held_by text NOT NULL,
    hold_reason text NOT NULL,
    held_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    audit_event_id uuid NOT NULL REFERENCES public.audit_events(id),
    CONSTRAINT payout_send_holds_pkey PRIMARY KEY (singleton),
    CONSTRAINT ck_payout_send_holds_singleton CHECK (singleton),
    CONSTRAINT ck_payout_send_holds_text CHECK (btrim(held_by) <> '' AND btrim(hold_reason) <> '')
);

ALTER TABLE public.payout_send_holds OWNER TO fiatless_schema_owner;

GRANT SELECT, INSERT, DELETE ON public.payout_send_holds TO fiatless_runtime;

COMMIT;
