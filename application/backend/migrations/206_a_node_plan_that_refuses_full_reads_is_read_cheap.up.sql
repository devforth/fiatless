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

-- A network whose node's plan refused full reads: the api reads it cheaply and the console warns, until a check finds
-- full reads served again and deletes the row. credits_per_second is the second's limit cheap reads keep under. A
-- console door marks check_requested_*, and the api checks the plan once no payout of the network is being sent.
CREATE TABLE public.node_read_modes (
    blockchain_id uuid NOT NULL,
    credits_per_second integer NOT NULL,
    reason text NOT NULL,
    since timestamp with time zone DEFAULT clock_timestamp() NOT NULL,
    check_requested_at timestamp with time zone,
    check_requested_by text,
    CONSTRAINT node_read_modes_pkey PRIMARY KEY (blockchain_id),
    CONSTRAINT fk_node_read_modes_blockchain FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id),
    CONSTRAINT ck_node_read_modes_reason CHECK (reason = ANY (ARRAY['per_second_limit', 'daily_credits'])),
    CONSTRAINT ck_node_read_modes_credits CHECK (credits_per_second > 0),
    CONSTRAINT ck_node_read_modes_check CHECK (
        (check_requested_at IS NULL AND check_requested_by IS NULL) OR
        (check_requested_at IS NOT NULL AND check_requested_by IS NOT NULL AND btrim(check_requested_by) <> ''))
);

GRANT SELECT, INSERT, UPDATE, DELETE ON public.node_read_modes TO fiatless_runtime;
GRANT SELECT ON public.node_read_modes TO fiatless_admin;
GRANT UPDATE (check_requested_at, check_requested_by) ON public.node_read_modes TO fiatless_admin;

CREATE TRIGGER node_read_modes_console_notify
    AFTER INSERT OR UPDATE OR DELETE ON public.node_read_modes
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

COMMIT;
