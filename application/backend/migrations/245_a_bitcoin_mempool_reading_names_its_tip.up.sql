BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 245 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

ALTER TABLE public.recovery_send_readings
    ADD COLUMN tip_position bigint,
    ADD COLUMN tip_hash text,
    ADD COLUMN seen_txids text[] NOT NULL DEFAULT '{}',
    ADD CONSTRAINT ck_recovery_send_readings_tip CHECK ((tip_position IS NULL) = (tip_hash IS NULL));
COMMENT ON COLUMN public.recovery_send_readings.tip_hash IS
    'The Bitcoin node''s best block, at tip_position, when its mempool was read: the reading counts while that block is '
    'canonical here, and NULL never counts. An EVM reading, of a nonce, has none.';
COMMENT ON COLUMN public.recovery_send_readings.seen_txids IS
    'The transactions of the old database a Bitcoin reading met in the mempool: the recovery waits until each is in a '
    'canonical block here, whether the node still shows it or not.';

GRANT UPDATE (tip_position, tip_hash, seen_txids) ON public.recovery_send_readings TO fiatless_runtime;
-- An earlier point opens a new recovery now: no door moves an open one's reach.
REVOKE UPDATE (restored_through) ON public.recovery_holds FROM fiatless_runtime;

COMMIT;
