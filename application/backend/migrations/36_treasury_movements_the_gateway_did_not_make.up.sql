BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 36 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 36 -- the ledger counts the treasury movements Fiatless did not make. The confirmation
-- worker posts them once a network's treasury history is complete for an asset, and records every
-- outside debit as an incident an operator acknowledges.

-- One row per network and asset whose treasury posting has opened; written once, by the catch-up.
CREATE TABLE public.treasury_funding_gates (
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    chain_asset_id uuid NOT NULL,
    opened_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    -- Highest block posted by the catch-up; incidents only above it.
    opened_position bigint NOT NULL,
    CONSTRAINT treasury_funding_gates_pkey PRIMARY KEY (blockchain_id, chain_asset_id),
    CONSTRAINT fk_treasury_funding_gates_asset
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets (id, blockchain_id)
);

ALTER TABLE public.treasury_funding_gates OWNER TO fiatless_schema_owner;

CREATE TABLE public.treasury_incidents (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    chain_transaction_id uuid NOT NULL,
    -- The treasury's index-0 wallets row.
    wallet_id uuid NOT NULL REFERENCES public.wallets(id),
    chain_asset_id uuid NOT NULL,
    -- The treasury's signed movement in this asset.
    amount numeric NOT NULL,
    kind text NOT NULL,
    detected_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    acknowledged_at timestamp with time zone,
    acknowledged_by text,
    acknowledgement_reason text,
    CONSTRAINT treasury_incidents_pkey PRIMARY KEY (id),
    CONSTRAINT uq_treasury_incidents_transaction_asset_kind UNIQUE (chain_transaction_id, chain_asset_id, kind),
    CONSTRAINT fk_treasury_incidents_transaction
        FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions (id, blockchain_id),
    CONSTRAINT fk_treasury_incidents_asset
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT ck_treasury_incidents_kind CHECK (kind IN ('outside_outflow', 'reserved_input_spent')),
    CONSTRAINT ck_treasury_incidents_acknowledgement CHECK (
        (acknowledged_at IS NULL) = (acknowledged_by IS NULL)
        AND (acknowledged_at IS NULL) = (acknowledgement_reason IS NULL)),
    CONSTRAINT ck_treasury_incidents_acknowledged_by CHECK (acknowledged_by IS NULL OR btrim(acknowledged_by) <> ''),
    CONSTRAINT ck_treasury_incidents_acknowledgement_reason CHECK (
        acknowledgement_reason IS NULL OR btrim(acknowledgement_reason) <> '')
);

ALTER TABLE public.treasury_incidents OWNER TO fiatless_schema_owner;

-- An incident is evidence: the one change allowed is acknowledging it, once.
CREATE FUNCTION public.guard_treasury_incident_acknowledgement() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'treasury incidents are evidence and are never deleted'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.acknowledged_at IS NOT NULL THEN
        RAISE EXCEPTION 'treasury incident % is already acknowledged', OLD.id
            USING ERRCODE = '55000';
    END IF;
    IF NEW.acknowledged_at IS NULL
       OR (NEW.id, NEW.blockchain_id, NEW.chain_transaction_id, NEW.wallet_id, NEW.chain_asset_id,
           NEW.amount, NEW.kind, NEW.detected_at)
          IS DISTINCT FROM
          (OLD.id, OLD.blockchain_id, OLD.chain_transaction_id, OLD.wallet_id, OLD.chain_asset_id,
           OLD.amount, OLD.kind, OLD.detected_at) THEN
        RAISE EXCEPTION 'a treasury incident may only be acknowledged'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.guard_treasury_incident_acknowledgement() OWNER TO fiatless_schema_owner;

CREATE TRIGGER treasury_incidents_acknowledgement_guard
    BEFORE UPDATE OR DELETE ON public.treasury_incidents
    FOR EACH ROW EXECUTE FUNCTION public.guard_treasury_incident_acknowledgement();

CREATE TRIGGER treasury_incidents_console_notify
    AFTER INSERT OR UPDATE ON public.treasury_incidents
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

-- The branch excludes a transaction whose hash a consolidation signed; without this it scans the table.
CREATE INDEX idx_bitcoin_sweep_intents_network_txid ON public.bitcoin_sweep_intents (blockchain_id, txid);

GRANT SELECT, INSERT ON public.treasury_funding_gates, public.treasury_incidents TO fiatless_runtime;
GRANT SELECT ON public.treasury_incidents TO fiatless_admin;
GRANT UPDATE (acknowledged_at, acknowledged_by, acknowledgement_reason)
    ON public.treasury_incidents TO fiatless_admin;

COMMIT;
