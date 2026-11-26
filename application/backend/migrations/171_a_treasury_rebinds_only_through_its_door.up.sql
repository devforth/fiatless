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

-- Each re-bind of a network's treasury, append-only: the binding it replaced, the one it wrote, and what the old
-- treasury's last readings held, which stays there outside the ledger.
CREATE TABLE public.chain_signer_binding_revisions (
    blockchain_id uuid NOT NULL,
    revision integer NOT NULL,
    previous_signer_profile character varying(100) NOT NULL,
    previous_derivation_scheme character varying(32) NOT NULL,
    previous_coin_type bigint NOT NULL,
    previous_main_address character varying(255) NOT NULL,
    previous_main_derivation_path character varying(255) NOT NULL,
    signer_profile character varying(100) NOT NULL,
    derivation_scheme character varying(32) NOT NULL,
    coin_type bigint NOT NULL,
    main_address character varying(255) NOT NULL,
    main_derivation_path character varying(255) NOT NULL,
    left_behind jsonb NOT NULL DEFAULT '[]'::jsonb,
    audit_event_id uuid NOT NULL,
    created_by text NOT NULL,
    change_reason text NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT transaction_timestamp(),
    CONSTRAINT chain_signer_binding_revisions_pkey PRIMARY KEY (blockchain_id, revision),
    CONSTRAINT chain_signer_binding_revisions_blockchain_id_fkey FOREIGN KEY (blockchain_id)
        REFERENCES public.chain_signer_bindings(blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT chain_signer_binding_revisions_audit_event_id_fkey FOREIGN KEY (audit_event_id)
        REFERENCES public.audit_events(id),
    CONSTRAINT ck_chain_signer_binding_revisions_revision CHECK (revision > 0),
    CONSTRAINT ck_chain_signer_binding_revisions_profile CHECK (
        signer_profile::text ~ '^[a-z][a-z0-9._-]{0,99}$'::text),
    CONSTRAINT ck_chain_signer_binding_revisions_scheme CHECK (
        derivation_scheme::text ~ '^[a-z][a-z0-9._-]{0,31}$'::text),
    CONSTRAINT ck_chain_signer_binding_revisions_coin_type CHECK (coin_type >= 0 AND coin_type < '2147483648'::bigint),
    CONSTRAINT ck_chain_signer_binding_revisions_values CHECK (
        btrim(main_address::text) <> '' AND btrim(main_derivation_path::text) <> ''
        AND btrim(created_by) <> '' AND btrim(change_reason) <> ''),
    CONSTRAINT ck_chain_signer_binding_revisions_changes CHECK (
        (signer_profile, derivation_scheme, coin_type, main_address, main_derivation_path)
        IS DISTINCT FROM (previous_signer_profile, previous_derivation_scheme, previous_coin_type,
                          previous_main_address, previous_main_derivation_path)),
    CONSTRAINT ck_chain_signer_binding_revisions_left_behind CHECK (jsonb_typeof(left_behind) = 'array')
);

ALTER TABLE public.chain_signer_binding_revisions OWNER TO fiatless_schema_owner;

-- A revision is the next one and starts from the binding as it stands; then it never changes.
CREATE FUNCTION public.guard_chain_signer_binding_revision() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'treasury binding revisions are append-only'
            USING ERRCODE = '55000';
    END IF;
    NEW.created_at := transaction_timestamp();
    IF NEW.revision IS DISTINCT FROM COALESCE((
           SELECT max(revision) FROM public.chain_signer_binding_revisions
            WHERE blockchain_id = NEW.blockchain_id), 0) + 1
       OR NOT EXISTS (
           SELECT 1 FROM public.chain_signer_bindings AS bound
            WHERE bound.blockchain_id = NEW.blockchain_id
              AND (bound.signer_profile, bound.derivation_scheme, bound.coin_type, bound.main_address,
                   bound.main_derivation_path)
                  = (NEW.previous_signer_profile, NEW.previous_derivation_scheme, NEW.previous_coin_type,
                     NEW.previous_main_address, NEW.previous_main_derivation_path)) THEN
        RAISE EXCEPTION 'a treasury binding revision follows the newest one and the binding as it stands'
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_revision_follows_the_binding';
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.guard_chain_signer_binding_revision() OWNER TO fiatless_schema_owner;

CREATE TRIGGER chain_signer_binding_revisions_append_only
    BEFORE INSERT OR UPDATE OR DELETE ON public.chain_signer_binding_revisions
    FOR EACH ROW EXECUTE FUNCTION public.guard_chain_signer_binding_revision();

-- Immutable, except an update this transaction's newest revision records field for field.
CREATE OR REPLACE FUNCTION public.reject_chain_signer_binding_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.blockchain_id = OLD.blockchain_id AND NEW.created_at = OLD.created_at
       AND EXISTS (
           SELECT 1 FROM public.chain_signer_binding_revisions AS revision
            WHERE revision.blockchain_id = OLD.blockchain_id
              AND revision.created_at = transaction_timestamp()
              AND revision.revision = (SELECT max(newest.revision) FROM public.chain_signer_binding_revisions AS newest
                                        WHERE newest.blockchain_id = OLD.blockchain_id)
              AND (revision.previous_signer_profile, revision.previous_derivation_scheme, revision.previous_coin_type,
                   revision.previous_main_address, revision.previous_main_derivation_path)
                  = (OLD.signer_profile, OLD.derivation_scheme, OLD.coin_type, OLD.main_address,
                     OLD.main_derivation_path)
              AND (revision.signer_profile, revision.derivation_scheme, revision.coin_type, revision.main_address,
                   revision.main_derivation_path, revision.created_by, revision.change_reason)
                  = (NEW.signer_profile, NEW.derivation_scheme, NEW.coin_type, NEW.main_address,
                     NEW.main_derivation_path, NEW.created_by, NEW.change_reason)) THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'chain signer bindings are immutable; provision a reviewed binding before activation'
        USING ERRCODE = '55000';
END;
$$;

-- The door: a network that took no money and issued no customer address moves to the treasury the running seed
-- derives. What the old treasury was last read to hold is recorded and its readings go, so nothing counts them.
CREATE FUNCTION public.rebind_chain_signer_binding(
    target_network uuid, new_profile text, new_scheme text, new_coin_type bigint, new_address text, new_path text,
    rebound_by text, rebind_reason text, audit_id uuid
) RETURNS integer
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    bound public.chain_signer_bindings%ROWTYPE;
    root uuid;
    next_revision integer;
    held jsonb;
BEGIN
    SELECT * INTO bound FROM public.chain_signer_bindings WHERE blockchain_id = target_network FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'network % has no treasury binding to replace', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_needs_a_binding';
    END IF;
    IF bound.signer_profile = new_profile AND bound.derivation_scheme = new_scheme AND bound.coin_type = new_coin_type
       AND bound.main_address = new_address AND bound.main_derivation_path = new_path THEN
        RAISE EXCEPTION 'the treasury is already bound to this identity'
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_changes_nothing';
    END IF;
    SELECT meta.id INTO root FROM public.wallet_meta AS meta WHERE meta.blockchain_id = target_network FOR UPDATE;
    -- The old seed's customer addresses would keep crediting money this seed can never sweep.
    IF EXISTS (SELECT 1 FROM public.deposit_wallets WHERE blockchain_id = target_network)
       OR EXISTS (SELECT 1 FROM public.wallets AS issued WHERE issued.meta_id = root AND issued."index" <> 0) THEN
        RAISE EXCEPTION 'network % issued customer addresses from the bound seed', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_customer_addresses';
    END IF;
    -- A ledger that counts anything here counts it at the old treasury.
    IF EXISTS (SELECT 1 FROM public.project_asset_postings WHERE blockchain_id = target_network) THEN
        RAISE EXCEPTION 'the ledger counts money on network %', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_ledger_counts_money';
    END IF;
    IF EXISTS (SELECT 1 FROM public.withdrawals
                WHERE blockchain_id = target_network AND status NOT IN ('confirmed', 'failed', 'cancelled')) THEN
        RAISE EXCEPTION 'a payout on network % is not finished', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_payout_in_flight';
    END IF;
    -- A walk of the old treasury would mark the new one's history complete.
    IF EXISTS (SELECT 1 FROM public.history_backfill_jobs AS job
                 JOIN public.wallets AS main ON main.id = job.wallet_id
                WHERE main.meta_id = root AND main."index" = 0
                  AND job.job_protocol = 1 AND job.status NOT IN ('completed', 'failed', 'dead', 'cancelled')) THEN
        RAISE EXCEPTION 'the old treasury''s history walk on network % is still running', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_history_running';
    END IF;

    SELECT COALESCE(jsonb_agg(jsonb_build_object(
               'chain_asset_id', custody.chain_asset_id, 'amount', trim_scale(custody.treasury_balance)::text,
               'position', custody.position, 'read_at', custody.read_at) ORDER BY custody.chain_asset_id), '[]'::jsonb)
      INTO held
      FROM public.treasury_custody AS custody
     WHERE custody.blockchain_id = target_network AND custody.treasury_balance > 0;
    next_revision := COALESCE((SELECT max(revision) FROM public.chain_signer_binding_revisions
                                WHERE blockchain_id = target_network), 0) + 1;
    INSERT INTO public.chain_signer_binding_revisions (
        blockchain_id, revision,
        previous_signer_profile, previous_derivation_scheme, previous_coin_type, previous_main_address,
        previous_main_derivation_path,
        signer_profile, derivation_scheme, coin_type, main_address, main_derivation_path,
        left_behind, audit_event_id, created_by, change_reason
    ) VALUES (
        target_network, next_revision,
        bound.signer_profile, bound.derivation_scheme, bound.coin_type, bound.main_address, bound.main_derivation_path,
        new_profile, new_scheme, new_coin_type, new_address, new_path,
        held, audit_id, rebound_by, rebind_reason
    );
    UPDATE public.chain_signer_bindings
       SET signer_profile = new_profile, derivation_scheme = new_scheme, coin_type = new_coin_type,
           main_address = new_address, main_derivation_path = new_path, activated_at = clock_timestamp(),
           created_by = rebound_by, change_reason = rebind_reason
     WHERE blockchain_id = target_network;
    IF root IS NOT NULL THEN
        UPDATE public.wallet_meta
           SET main_wallet = new_address, history_sync_status = 'pending', history_sync_failure_code = NULL,
               history_sync_failure_message = NULL, history_sync_failure_retryable = NULL,
               history_sync_completed_at = NULL, history_enrollment_attempts = 0, history_enrollment_error = NULL,
               history_enrollment_error_at = NULL
         WHERE id = root;
        UPDATE public.wallets AS main SET address = new_address, derivation_path = new_path
         WHERE main.meta_id = root AND main."index" = 0;
    END IF;
    DELETE FROM public.treasury_custody WHERE blockchain_id = target_network;
    RETURN next_revision;
END;
$$;

ALTER FUNCTION public.rebind_chain_signer_binding(uuid, text, text, bigint, text, text, text, text, uuid)
    OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.rebind_chain_signer_binding(uuid, text, text, bigint, text, text, text, text, uuid)
    FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.rebind_chain_signer_binding(uuid, text, text, bigint, text, text, text, text, uuid)
    TO fiatless_runtime;
REVOKE ALL ON FUNCTION public.guard_chain_signer_binding_revision() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.guard_chain_signer_binding_revision() TO fiatless_runtime;

-- The runtime writes revisions only through the door; the console reads them through the api.
GRANT SELECT ON public.chain_signer_binding_revisions TO fiatless_runtime;

COMMIT;
