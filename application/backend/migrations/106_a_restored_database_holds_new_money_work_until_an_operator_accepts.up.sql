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

-- A point-in-time restore forgets the payouts sent and the deposit addresses handed out after its point; the chain
-- does not. While a recovery is open no payout or sweep is claimed and no address is handed out, until an operator
-- has matched the treasury's transfers the restored database does not know and accepted the recovery.

-- The cluster the api last recorded. A new timeline (a point-in-time restore, a failover) or a new cluster (a
-- restored dump) holds new money work until a person looks.
CREATE TABLE public.database_identities (
    singleton boolean NOT NULL DEFAULT true,
    system_identifier text NOT NULL,
    timeline bigint NOT NULL,
    recorded_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT database_identities_pkey PRIMARY KEY (singleton),
    CONSTRAINT ck_database_identities_singleton CHECK (singleton),
    CONSTRAINT ck_database_identities_identity CHECK (system_identifier ~ '^[0-9]+$' AND timeline > 0)
);

ALTER TABLE public.database_identities OWNER TO fiatless_schema_owner;

CREATE TABLE public.recovery_holds (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    cause text NOT NULL,
    -- What the restored database had read: the declared recovery point, or its newest task run.
    restored_through timestamp with time zone NOT NULL,
    opened_by text NOT NULL,
    open_reason text NOT NULL,
    open_audit_event_id uuid NOT NULL REFERENCES public.audit_events(id),
    opened_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    accepted_by text,
    accept_reason text,
    accept_audit_event_id uuid REFERENCES public.audit_events(id),
    accepted_at timestamp with time zone,
    CONSTRAINT recovery_holds_pkey PRIMARY KEY (id),
    CONSTRAINT ck_recovery_holds_cause CHECK (cause IN ('declared', 'database_identity_changed')),
    CONSTRAINT ck_recovery_holds_opened CHECK (btrim(opened_by) <> '' AND btrim(open_reason) <> ''),
    CONSTRAINT ck_recovery_holds_acceptance CHECK (
        (accepted_at IS NULL AND accepted_by IS NULL AND accept_reason IS NULL AND accept_audit_event_id IS NULL) OR
        (accepted_at IS NOT NULL AND btrim(accepted_by) <> '' AND btrim(accept_reason) <> '' AND
         accept_audit_event_id IS NOT NULL))
);

ALTER TABLE public.recovery_holds OWNER TO fiatless_schema_owner;

CREATE UNIQUE INDEX uq_recovery_holds_open ON public.recovery_holds ((true)) WHERE accepted_at IS NULL;

-- Per network, the highest deposit index an operator says was handed out; allocation resumes above it.
CREATE TABLE public.recovery_index_floors (
    hold_id uuid NOT NULL REFERENCES public.recovery_holds(id),
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    restored_last_index integer NOT NULL,
    index_floor integer NOT NULL,
    audit_event_id uuid NOT NULL REFERENCES public.audit_events(id),
    set_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT recovery_index_floors_pkey PRIMARY KEY (hold_id, blockchain_id),
    CONSTRAINT ck_recovery_index_floors_floor CHECK (restored_last_index >= 0 AND index_floor >= restored_last_index)
);

ALTER TABLE public.recovery_index_floors OWNER TO fiatless_schema_owner;

-- An operator's decision on a treasury transfer the restored database did not know: the restored payout it paid,
-- or an incident.
CREATE TABLE public.recovery_outflow_decisions (
    chain_transaction_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    hold_id uuid NOT NULL REFERENCES public.recovery_holds(id),
    decision text NOT NULL,
    withdrawal_id uuid,
    audit_event_id uuid NOT NULL REFERENCES public.audit_events(id),
    decided_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT recovery_outflow_decisions_pkey PRIMARY KEY (chain_transaction_id),
    CONSTRAINT fk_recovery_outflow_decisions_transaction
        FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions (id, blockchain_id),
    CONSTRAINT fk_recovery_outflow_decisions_withdrawal
        FOREIGN KEY (withdrawal_id, blockchain_id) REFERENCES public.withdrawals (id, blockchain_id),
    CONSTRAINT ck_recovery_outflow_decisions_decision CHECK (
        (decision = 'payout' AND withdrawal_id IS NOT NULL) OR (decision = 'incident' AND withdrawal_id IS NULL))
);

ALTER TABLE public.recovery_outflow_decisions OWNER TO fiatless_schema_owner;

CREATE UNIQUE INDEX uq_recovery_outflow_decisions_withdrawal
    ON public.recovery_outflow_decisions (withdrawal_id) WHERE withdrawal_id IS NOT NULL;

-- The EVM payout lane's first checked treasury nonce during a recovery: no transaction of the old database is still on
-- its way or in a block the scanner has not read. An EVM transaction never expires, so a scan alone cannot say it.
CREATE TABLE public.recovery_nonce_readings (
    hold_id uuid NOT NULL REFERENCES public.recovery_holds(id),
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    read_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT recovery_nonce_readings_pkey PRIMARY KEY (hold_id, blockchain_id)
);

ALTER TABLE public.recovery_nonce_readings OWNER TO fiatless_schema_owner;

-- The cluster's identity now; NULL where the server does not say, which turns detection off and never refuses.
CREATE FUNCTION public.database_identity_now(OUT system_identifier text, OUT timeline bigint)
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    SELECT control.system_identifier::text,
           ('x' || substr(pg_walfile_name(pg_current_wal_lsn()), 1, 8))::bit(32)::bigint
      INTO system_identifier, timeline
      FROM pg_control_system() AS control;
EXCEPTION WHEN OTHERS THEN
    system_identifier := NULL;
    timeline := NULL;
END;
$$;

ALTER FUNCTION public.database_identity_now() OWNER TO fiatless_schema_owner;

-- An open recovery, or a cluster other than the one recorded: either holds new money work.
CREATE FUNCTION public.recovery_hold_open() RETURNS boolean
    LANGUAGE sql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (SELECT 1 FROM public.recovery_holds WHERE accepted_at IS NULL)
        OR EXISTS (
            SELECT 1
              FROM public.database_identities AS recorded
             CROSS JOIN public.database_identity_now() AS current_identity
             WHERE current_identity.system_identifier IS NOT NULL
               AND (recorded.system_identifier, recorded.timeline)
                   IS DISTINCT FROM (current_identity.system_identifier, current_identity.timeline))
$$;

ALTER FUNCTION public.recovery_hold_open() OWNER TO fiatless_schema_owner;

-- The authoritative fence behind every claim's gate: a payout, a sweep leg or run, or a deposit address.
CREATE FUNCTION public.hold_new_work_during_recovery() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    claimed boolean;
BEGIN
    IF TG_TABLE_NAME = 'withdrawals' THEN
        claimed := OLD.status = 'queued' AND NEW.status = 'signing';
    ELSIF TG_TABLE_NAME = 'deposit_wallets' THEN
        claimed := NEW.attempt_count > OLD.attempt_count;
    ELSE
        claimed := NEW.lease_fencing_token > OLD.lease_fencing_token;
    END IF;
    -- Nested, not ANDed: every other update of these rows reads nothing.
    IF NOT claimed THEN
        RETURN NEW;
    END IF;
    IF NOT public.recovery_hold_open() THEN
        RETURN NEW;
    END IF;
    -- recovery-match-payout's own claim settles a payout the chain shows paid; it signs nothing.
    IF TG_TABLE_NAME = 'withdrawals' AND EXISTS (
        SELECT 1
          FROM public.recovery_outflow_decisions AS decision
          JOIN public.recovery_holds AS hold ON hold.id = decision.hold_id AND hold.accepted_at IS NULL
         WHERE decision.withdrawal_id = NEW.id) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION '% % waits while a point-in-time recovery is open: run fiatless recovery-status',
        TG_TABLE_NAME, NEW.id
        USING ERRCODE = '55000';
END;
$$;

ALTER FUNCTION public.hold_new_work_during_recovery() OWNER TO fiatless_schema_owner;

CREATE TRIGGER withdrawals_recovery_hold
    BEFORE UPDATE ON public.withdrawals
    FOR EACH ROW EXECUTE FUNCTION public.hold_new_work_during_recovery();

CREATE TRIGGER evm_sweep_leg_executions_recovery_hold
    BEFORE UPDATE ON public.evm_sweep_leg_executions
    FOR EACH ROW EXECUTE FUNCTION public.hold_new_work_during_recovery();

CREATE TRIGGER bitcoin_sweep_runs_recovery_hold
    BEFORE UPDATE ON public.bitcoin_sweep_runs
    FOR EACH ROW EXECUTE FUNCTION public.hold_new_work_during_recovery();

CREATE TRIGGER deposit_wallets_recovery_hold
    BEFORE UPDATE ON public.deposit_wallets
    FOR EACH ROW EXECUTE FUNCTION public.hold_new_work_during_recovery();

REVOKE ALL ON FUNCTION public.database_identity_now() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.database_identity_now() TO fiatless_runtime;
REVOKE ALL ON FUNCTION public.recovery_hold_open() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.recovery_hold_open() TO fiatless_runtime;
REVOKE ALL ON FUNCTION public.hold_new_work_during_recovery() FROM PUBLIC;

-- Evidence: the doors and the EVM payout lane append; the runtime updates only a hold's acceptance and reach, and a
-- floor's level.
GRANT SELECT, INSERT, UPDATE ON public.database_identities TO fiatless_runtime;
GRANT SELECT, INSERT ON public.recovery_holds, public.recovery_index_floors, public.recovery_outflow_decisions,
                        public.recovery_nonce_readings
    TO fiatless_runtime;
GRANT UPDATE (restored_through, accepted_by, accept_reason, accept_audit_event_id, accepted_at)
    ON public.recovery_holds TO fiatless_runtime;
GRANT UPDATE (index_floor, audit_event_id, set_at) ON public.recovery_index_floors TO fiatless_runtime;

COMMIT;
