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

-- A treasury pending nonce the gateway did not allocate holds its network's payouts until a block below the followed
-- reorg depth spends it, and a nonce left empty below a waiting payout has an audited door.

-- The newest out-of-band pending nonce the payout lane saw on a network; gone once it is spent or dropped.
CREATE TABLE public.evm_treasury_nonce_drifts (
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    address text NOT NULL,
    pending_nonce numeric NOT NULL,
    next_nonce numeric NOT NULL,
    observed_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT evm_treasury_nonce_drifts_pkey PRIMARY KEY (blockchain_id, address),
    CONSTRAINT ck_evm_treasury_nonce_drifts_address CHECK (address ~ '^0x[0-9a-f]{40}$'),
    CONSTRAINT ck_evm_treasury_nonce_drifts_nonces CHECK (
        next_nonce >= 0 AND trunc(next_nonce) = next_nonce AND pending_nonce > next_nonce AND
        trunc(pending_nonce) = pending_nonce AND pending_nonce <= 18446744073709551615)
);

ALTER TABLE public.evm_treasury_nonce_drifts OWNER TO fiatless_schema_owner;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.evm_treasury_nonce_drifts TO fiatless_runtime;

-- An operator's request to fill an empty treasury nonce below a waiting payout with a zero-value transfer to itself,
-- which the payout lane signs. One live fill per nonce.
CREATE TABLE public.evm_nonce_gap_fills (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL,
    address text NOT NULL,
    nonce numeric NOT NULL,
    withdrawal_id uuid NOT NULL,
    status text NOT NULL DEFAULT 'requested',
    refusal_code text,
    tx_hash text,
    signed_transaction_bytes bytea,
    signed_at timestamp with time zone,
    requested_by text NOT NULL,
    reason text NOT NULL,
    audit_event_id uuid NOT NULL REFERENCES public.audit_events(id),
    created_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    updated_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT evm_nonce_gap_fills_pkey PRIMARY KEY (id),
    CONSTRAINT fk_evm_nonce_gap_fills_withdrawal
        FOREIGN KEY (withdrawal_id, blockchain_id) REFERENCES public.withdrawals (id, blockchain_id),
    CONSTRAINT ck_evm_nonce_gap_fills_address CHECK (address ~ '^0x[0-9a-f]{40}$'),
    CONSTRAINT ck_evm_nonce_gap_fills_nonce CHECK (
        nonce >= 0 AND trunc(nonce) = nonce AND nonce < 18446744073709551615),
    CONSTRAINT ck_evm_nonce_gap_fills_lifecycle CHECK (
        (status = 'requested' AND refusal_code IS NULL AND tx_hash IS NULL AND
         signed_transaction_bytes IS NULL AND signed_at IS NULL) OR
        (status IN ('signed', 'filled') AND refusal_code IS NULL AND tx_hash IS NOT NULL AND
         tx_hash ~ '^0x[0-9a-f]{64}$' AND signed_transaction_bytes IS NOT NULL AND signed_at IS NOT NULL) OR
        (status = 'refused' AND refusal_code IS NOT NULL AND refusal_code ~ '^[a-z][a-z_]{0,99}$' AND
         tx_hash IS NULL AND signed_transaction_bytes IS NULL AND signed_at IS NULL)),
    CONSTRAINT ck_evm_nonce_gap_fills_request CHECK (btrim(requested_by) <> '' AND btrim(reason) <> '')
);

ALTER TABLE public.evm_nonce_gap_fills OWNER TO fiatless_schema_owner;

CREATE UNIQUE INDEX uq_evm_nonce_gap_fills_live
    ON public.evm_nonce_gap_fills (blockchain_id, address, nonce)
    WHERE status <> 'refused';

-- Only a nonce no bytes of ours were ever signed at, below the waiting payout's own; signed bytes never change.
CREATE FUNCTION public.guard_evm_nonce_gap_fill() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'a nonce gap fill is evidence and is never deleted'
            USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'UPDATE' THEN
        IF (NEW.id, NEW.blockchain_id, NEW.address, NEW.nonce, NEW.withdrawal_id, NEW.requested_by, NEW.reason,
            NEW.audit_event_id, NEW.created_at)
           IS DISTINCT FROM
           (OLD.id, OLD.blockchain_id, OLD.address, OLD.nonce, OLD.withdrawal_id, OLD.requested_by, OLD.reason,
            OLD.audit_event_id, OLD.created_at) OR
           (OLD.status <> 'requested' AND (NEW.tx_hash, NEW.signed_transaction_bytes, NEW.signed_at)
               IS DISTINCT FROM (OLD.tx_hash, OLD.signed_transaction_bytes, OLD.signed_at)) OR
           (OLD.status IN ('filled', 'refused') AND NEW IS DISTINCT FROM OLD) THEN
            RAISE EXCEPTION 'a nonce gap fill changes only its status, once signed never its bytes'
                USING ERRCODE = '55000';
        END IF;
        IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
            (OLD.status = 'requested' AND NEW.status IN ('signed', 'refused')) OR
            (OLD.status = 'signed' AND NEW.status = 'filled')) THEN
            RAISE EXCEPTION 'invalid nonce gap fill transition % -> %', OLD.status, NEW.status
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF (TG_OP = 'INSERT' OR (NEW.status = 'signed' AND OLD.status = 'requested')) AND (
        NOT EXISTS (
            SELECT 1
              FROM public.evm_nonce_allocations AS waiting
              JOIN public.signed_transaction_intents AS intent
                ON intent.evm_nonce_allocation_id = waiting.id AND intent.withdrawal_id = waiting.withdrawal_id
             WHERE waiting.withdrawal_id = NEW.withdrawal_id
               AND waiting.blockchain_id = NEW.blockchain_id
               AND waiting.address = NEW.address
               AND waiting.nonce > NEW.nonce
               AND waiting.status IN ('broadcast', 'reconciliation_required')) OR
        EXISTS (
            SELECT 1
              FROM public.evm_nonce_allocations AS ours
              JOIN public.signed_transaction_intents AS intent
                ON intent.evm_nonce_allocation_id = ours.id AND intent.withdrawal_id = ours.withdrawal_id
             WHERE ours.blockchain_id = NEW.blockchain_id AND ours.address = NEW.address
               AND ours.nonce = NEW.nonce) OR
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_nonce_allocations AS ours
              JOIN public.evm_sweep_signed_transaction_intents AS intent
                ON intent.evm_sweep_nonce_allocation_id = ours.id
             WHERE ours.blockchain_id = NEW.blockchain_id AND ours.address = NEW.address
               AND ours.nonce = NEW.nonce)) THEN
        RAISE EXCEPTION 'a nonce gap fill takes only a nonce never signed by the gateway, below a waiting payout'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.guard_evm_nonce_gap_fill() OWNER TO fiatless_schema_owner;

CREATE TRIGGER evm_nonce_gap_fills_guard
    BEFORE INSERT OR UPDATE OR DELETE ON public.evm_nonce_gap_fills
    FOR EACH ROW EXECUTE FUNCTION public.guard_evm_nonce_gap_fill();

GRANT SELECT, INSERT ON public.evm_nonce_gap_fills TO fiatless_runtime;
GRANT UPDATE (status, refusal_code, tx_hash, signed_transaction_bytes, signed_at, updated_at)
    ON public.evm_nonce_gap_fills TO fiatless_runtime;

COMMIT;
