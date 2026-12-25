BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 229 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- An api of the build before may still open a case until its own transaction ends.
LOCK TABLE public.outbound_canonical_reorg_cases IN SHARE MODE;

DO $refuse$
DECLARE
    unresolved bigint;
BEGIN
    SELECT count(*) INTO unresolved FROM public.outbound_canonical_reorg_cases WHERE status <> 'resolved';
    IF unresolved > 0 THEN
        RAISE EXCEPTION '% payout reorg case(s) are open, and from this version nothing closes one or lifts its freeze. Nothing was changed: record the version before this one with fiatless migrate force, and on that release wait until each transaction lands again or end its case with fiatless supersede-reorg-case; then migrate again', unresolved
            USING ERRCODE = '55000';
    END IF;
END;
$refuse$;

-- An api of the build before halts its scanner on such a reorg instead: nothing here would close the case it opened.
REVOKE INSERT ON public.outbound_canonical_reorg_cases FROM fiatless_runtime;

-- A confirmed payout whose transaction landed again as a failure is named, for a person to decide.
ALTER TABLE public.treasury_incidents
    DROP CONSTRAINT ck_treasury_incidents_kind,
    ADD CONSTRAINT ck_treasury_incidents_kind CHECK (
        kind IN (
            'outside_outflow', 'reserved_input_spent', 'fee_hold_overrun', 'transfer_shortfall',
            'failed_payout_landed', 'rent_hold_overrun', 'confirmed_payout_failed'
        )
    );

-- The two events a reorg of a payout sent are gone. An endpoint that chose nothing else hears payout.failed, which now
-- tells the merchant of a payout a reorg undid.
UPDATE public.webhook_endpoints
   SET events = COALESCE(NULLIF(array_remove(array_remove(events, 'payout.reorg_detected'), 'payout.reorg_resolved'), '{}'),
                         ARRAY['payout.failed'])
 WHERE events && ARRAY['payout.reorg_detected', 'payout.reorg_resolved'];

COMMIT;
