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

-- The merchant's own reference for a payout, unique for good: a retry after its idempotency key expired finds it.
ALTER TABLE public.withdrawals ADD COLUMN external_id character varying(255);
ALTER TABLE public.withdrawals
    ADD CONSTRAINT withdrawals_external_id_check CHECK ((btrim((external_id)::text) <> ''::text)),
    ADD CONSTRAINT uq_withdrawals_external_id UNIQUE (external_id);

-- Part of the payout's identity, as its destination is.
CREATE FUNCTION public.protect_withdrawal_external_id() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'withdrawal command identity is immutable'
        USING ERRCODE = '55000';
END;
$$;

ALTER FUNCTION public.protect_withdrawal_external_id() OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.protect_withdrawal_external_id() FROM PUBLIC;

CREATE TRIGGER withdrawals_external_id_guard BEFORE UPDATE OF external_id ON public.withdrawals
    FOR EACH ROW WHEN (NEW.external_id IS DISTINCT FROM OLD.external_id)
    EXECUTE FUNCTION public.protect_withdrawal_external_id();

-- Version 39's body with the reference; jsonb_strip_nulls leaves it out of a payout created without one.
CREATE OR REPLACE FUNCTION public.withdrawal_event_payload(withdrawal public.withdrawals) RETURNS jsonb
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT jsonb_strip_nulls(jsonb_build_object(
        'withdrawal_id', withdrawal.id::text,
        'external_id', withdrawal.external_id,
        'network_id', withdrawal.blockchain_id::text,
        'status', withdrawal.status,
        'transaction_id', withdrawal.chain_transaction_id::text,
        'tx_hash', withdrawal.tx_hash,
        'failure_code', withdrawal.failure_code,
        'amounts', jsonb_build_array(jsonb_build_object(
            'asset_id', withdrawal.chain_asset_id::text,
            'amount', withdrawal.raw_amount
        ))
    ));
$$;

COMMIT;
