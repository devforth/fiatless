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

-- An operator's word that an outside outflow which pays a queued payout exactly did not pay it: release-repeated-payout
-- writes one per outflow it releases the payout from, with its audit row.
CREATE TABLE public.repeated_payout_releases (
    withdrawal_id uuid NOT NULL REFERENCES public.withdrawals(id),
    chain_transaction_id uuid NOT NULL REFERENCES public.chain_transactions(id),
    audit_event_id uuid NOT NULL REFERENCES public.audit_events(id),
    released_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT repeated_payout_releases_pkey PRIMARY KEY (withdrawal_id, chain_transaction_id)
);

ALTER TABLE public.repeated_payout_releases OWNER TO fiatless_schema_owner;

GRANT SELECT, INSERT ON public.repeated_payout_releases TO fiatless_runtime;

-- A payout an outflow already paid (a restore lost its send, an old send landed late, a send by hand, a failed payout's
-- send landed): a treasury incident on its network and asset, acknowledged or not, whose transaction
-- withdrawal_transfer_movement calls paid for it, and that no operator released it from. Every payout claim leaves it
-- queued; sqlfrag.NoRepeatHold reads the same incidents.
CREATE FUNCTION public.payout_repeats_outflow(p_withdrawal_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $function$
    SELECT EXISTS (
        SELECT 1
          FROM public.withdrawals AS withdrawal
          JOIN public.treasury_incidents AS incident
            ON incident.blockchain_id = withdrawal.blockchain_id
           AND incident.chain_asset_id = withdrawal.chain_asset_id
           AND incident.kind IN ('outside_outflow', 'reserved_input_spent', 'failed_payout_landed')
         WHERE withdrawal.id = p_withdrawal_id
           AND public.withdrawal_transfer_movement(withdrawal.id, incident.chain_transaction_id) = 'paid'
           AND NOT EXISTS (
               SELECT 1 FROM public.repeated_payout_releases AS released
                WHERE released.withdrawal_id = withdrawal.id
                  AND released.chain_transaction_id = incident.chain_transaction_id))
$function$;

ALTER FUNCTION public.payout_repeats_outflow(uuid) OWNER TO fiatless_schema_owner;

GRANT EXECUTE ON FUNCTION public.payout_repeats_outflow(uuid) TO fiatless_runtime;

COMMIT;
