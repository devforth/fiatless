BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback: version 175's objects, from version 173's pg_dump (174 and 175 change none of them). The lock and the
-- evidence guard are the previous head's.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items,
           public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_native_plans,
           public.evm_sweep_erc20_plans,
           public.evm_sweep_erc20_plan_legs,
           public.evm_sweep_balance_observations,
           public.evm_sweep_erc20_balance_observations,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_transaction_links,
           public.evm_sweep_fee_settlements
    IN ACCESS EXCLUSIVE MODE;

DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

CREATE FUNCTION public.reject_asset_allowlist_revision_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'asset allowlist revisions are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_asset_allowlist_revision_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_asset_allowlist_revision_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_asset_allowlist_revision_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_audit_event_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'audit events are append-only'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_audit_event_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_audit_event_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_audit_event_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_bitcoin_sweep_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'Bitcoin sweep intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_bitcoin_sweep_intent_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_bitcoin_sweep_intent_mutation() FROM PUBLIC;

CREATE FUNCTION public.reject_bitcoin_sweep_link_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'Bitcoin sweep transaction links are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_bitcoin_sweep_link_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_bitcoin_sweep_link_mutation() FROM PUBLIC;

CREATE FUNCTION public.reject_bitcoin_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'Bitcoin transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_bitcoin_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_bitcoin_transaction_intent_mutation() FROM PUBLIC;

CREATE FUNCTION public.reject_chain_runtime_identity_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'chain runtime identities are immutable; insert an explicit binding before activation'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_chain_runtime_identity_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_chain_runtime_identity_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_chain_runtime_identity_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_confirmation_policy_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'confirmation policies are immutable; create a new version'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_confirmation_policy_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_confirmation_policy_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_confirmation_policy_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_deposit_requested_asset_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'requested deposit assets are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_deposit_requested_asset_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_deposit_requested_asset_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_deposit_requested_asset_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_evm_fee_policy_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM fee policies are immutable; write the next revision'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_fee_policy_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_evm_fee_policy_mutation() FROM PUBLIC;

CREATE FUNCTION public.reject_evm_sweep_balance_observation_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep balance observations are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_balance_observation_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_evm_sweep_balance_observation_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_evm_sweep_balance_observation_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_evm_sweep_canonical_reorg_account_fence_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep canonical reorg account fences are append-only'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_canonical_reorg_account_fence_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_evm_sweep_canonical_reorg_account_fence_mutation() FROM PUBLIC;

CREATE FUNCTION public.reject_evm_sweep_erc20_balance_observation_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep ERC-20 balance observations are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_erc20_balance_observation_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_evm_sweep_erc20_balance_observation_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_evm_sweep_erc20_balance_observation_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_evm_sweep_erc20_plan_leg_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep ERC-20 plan legs are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_erc20_plan_leg_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_evm_sweep_erc20_plan_leg_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_evm_sweep_erc20_plan_leg_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_evm_sweep_erc20_plan_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep ERC-20 plans are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_erc20_plan_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_evm_sweep_erc20_plan_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_evm_sweep_erc20_plan_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_evm_sweep_native_plan_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep native plans are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_native_plan_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_evm_sweep_native_plan_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_evm_sweep_native_plan_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_evm_sweep_signed_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'signed EVM sweep transaction identity and bytes are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_signed_intent_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_evm_sweep_signed_intent_mutation() FROM PUBLIC;

CREATE FUNCTION public.reject_evm_sweep_transaction_link_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep transaction links are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_evm_sweep_transaction_link_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_evm_sweep_transaction_link_mutation() FROM PUBLIC;

CREATE FUNCTION public.reject_history_backfill_job_asset_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'history backfill job asset snapshots are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_history_backfill_job_asset_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_history_backfill_job_asset_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_history_backfill_job_asset_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_outbound_canonical_reorg_link_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'outbound canonical reorg ownership links are append-only'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_outbound_canonical_reorg_link_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_outbound_canonical_reorg_link_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_outbound_canonical_reorg_link_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_project_asset_posting_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'project asset postings are append-only'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_project_asset_posting_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_project_asset_posting_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_project_asset_posting_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_project_chain_transaction_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'project transaction visibility links are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_project_chain_transaction_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_project_chain_transaction_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_project_chain_transaction_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_signed_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'signed transaction identity and bytes are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_signed_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_signed_transaction_intent_mutation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_signed_transaction_intent_mutation() TO fiatless_runtime;

CREATE FUNCTION public.reject_solana_sweep_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    RAISE EXCEPTION 'Solana sweep transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_solana_sweep_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_solana_sweep_transaction_intent_mutation() FROM PUBLIC;

CREATE FUNCTION public.reject_solana_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'Solana transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_solana_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_solana_transaction_intent_mutation() FROM PUBLIC;

CREATE FUNCTION public.reject_tron_sweep_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    RAISE EXCEPTION 'Tron sweep transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_tron_sweep_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_tron_sweep_transaction_intent_mutation() FROM PUBLIC;

CREATE FUNCTION public.reject_tron_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'Tron transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_tron_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_tron_transaction_intent_mutation() FROM PUBLIC;

CREATE FUNCTION public.reject_xrpl_sweep_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    RAISE EXCEPTION 'XRPL sweep transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_xrpl_sweep_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_xrpl_sweep_transaction_intent_mutation() FROM PUBLIC;

CREATE FUNCTION public.reject_xrpl_transaction_intent_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    RAISE EXCEPTION 'XRPL transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;


ALTER FUNCTION public.reject_xrpl_transaction_intent_mutation() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.reject_xrpl_transaction_intent_mutation() FROM PUBLIC;

CREATE OR REPLACE TRIGGER asset_allowlist_revisions_immutable BEFORE DELETE OR UPDATE ON public.asset_allowlist_revisions FOR EACH ROW EXECUTE FUNCTION public.reject_asset_allowlist_revision_mutation();

CREATE OR REPLACE TRIGGER audit_events_append_only BEFORE DELETE OR UPDATE ON public.audit_events FOR EACH ROW EXECUTE FUNCTION public.reject_audit_event_mutation();

CREATE OR REPLACE TRIGGER bitcoin_sweep_intents_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_sweep_intents FOR EACH ROW EXECUTE FUNCTION public.reject_bitcoin_sweep_intent_mutation();

CREATE OR REPLACE TRIGGER bitcoin_sweep_transaction_links_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_sweep_transaction_links FOR EACH ROW EXECUTE FUNCTION public.reject_bitcoin_sweep_link_mutation();

CREATE OR REPLACE TRIGGER bitcoin_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_bitcoin_transaction_intent_mutation();

CREATE OR REPLACE TRIGGER chain_runtime_identities_immutable BEFORE DELETE OR UPDATE ON public.chain_runtime_identities FOR EACH ROW EXECUTE FUNCTION public.reject_chain_runtime_identity_mutation();

CREATE OR REPLACE TRIGGER confirmation_policies_immutable BEFORE DELETE OR UPDATE ON public.confirmation_policies FOR EACH ROW EXECUTE FUNCTION public.reject_confirmation_policy_mutation();

CREATE OR REPLACE TRIGGER deposit_requested_assets_immutable BEFORE DELETE OR UPDATE ON public.deposit_wallet_requested_assets FOR EACH ROW EXECUTE FUNCTION public.reject_deposit_requested_asset_mutation();

CREATE OR REPLACE TRIGGER evm_fee_policies_immutable BEFORE DELETE OR UPDATE ON public.evm_fee_policies FOR EACH ROW EXECUTE FUNCTION public.reject_evm_fee_policy_mutation();

CREATE OR REPLACE TRIGGER evm_sweep_balance_observations_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_balance_observations FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_balance_observation_mutation();

CREATE OR REPLACE TRIGGER evm_sweep_canonical_reorg_account_fences_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_canonical_reorg_account_fences FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_canonical_reorg_account_fence_mutation();

CREATE OR REPLACE TRIGGER evm_sweep_erc20_balance_observations_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_erc20_balance_observations FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_erc20_balance_observation_mutation();

CREATE OR REPLACE TRIGGER evm_sweep_erc20_plan_legs_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_erc20_plan_legs FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_erc20_plan_leg_mutation();

CREATE OR REPLACE TRIGGER evm_sweep_erc20_plans_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_erc20_plans FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_erc20_plan_mutation();

CREATE OR REPLACE TRIGGER evm_sweep_native_plans_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_native_plans FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_native_plan_mutation();

CREATE OR REPLACE TRIGGER evm_sweep_signed_intents_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_signed_intent_mutation();

CREATE OR REPLACE TRIGGER evm_sweep_transaction_links_immutable BEFORE DELETE OR UPDATE ON public.evm_sweep_transaction_links FOR EACH ROW EXECUTE FUNCTION public.reject_evm_sweep_transaction_link_mutation();

CREATE OR REPLACE TRIGGER history_backfill_job_assets_immutable BEFORE DELETE OR UPDATE ON public.history_backfill_job_assets FOR EACH ROW EXECUTE FUNCTION public.reject_history_backfill_job_asset_mutation();

CREATE OR REPLACE TRIGGER outbound_canonical_reorg_account_fences_append_only BEFORE DELETE OR UPDATE ON public.outbound_canonical_reorg_account_fences FOR EACH ROW EXECUTE FUNCTION public.reject_outbound_canonical_reorg_link_mutation();

CREATE OR REPLACE TRIGGER outbound_canonical_reorg_posting_links_append_only BEFORE DELETE OR UPDATE ON public.outbound_canonical_reorg_posting_links FOR EACH ROW EXECUTE FUNCTION public.reject_outbound_canonical_reorg_link_mutation();

CREATE OR REPLACE TRIGGER project_asset_postings_append_only BEFORE DELETE OR UPDATE ON public.project_asset_postings FOR EACH ROW EXECUTE FUNCTION public.reject_project_asset_posting_mutation();

CREATE OR REPLACE TRIGGER project_chain_transaction_roles_immutable BEFORE DELETE OR UPDATE ON public.project_chain_transaction_roles FOR EACH ROW EXECUTE FUNCTION public.reject_project_chain_transaction_mutation();

CREATE OR REPLACE TRIGGER signed_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_signed_transaction_intent_mutation();

CREATE OR REPLACE TRIGGER solana_sweep_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.solana_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_solana_sweep_transaction_intent_mutation();

CREATE OR REPLACE TRIGGER solana_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.solana_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_solana_transaction_intent_mutation();

CREATE OR REPLACE TRIGGER tron_sweep_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.tron_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_tron_sweep_transaction_intent_mutation();

CREATE OR REPLACE TRIGGER tron_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.tron_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_tron_transaction_intent_mutation();

CREATE OR REPLACE TRIGGER xrpl_sweep_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.xrpl_sweep_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_xrpl_sweep_transaction_intent_mutation();

CREATE OR REPLACE TRIGGER xrpl_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.xrpl_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_xrpl_transaction_intent_mutation();

DROP FUNCTION public.reject_mutation();

CREATE FUNCTION public.mirror_project_chain_transaction_compatibility() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO project_chain_transactions (
        chain_transaction_id, blockchain_id, source, created_at
    ) VALUES (
        NEW.chain_transaction_id, NEW.blockchain_id,
        NEW.role, NEW.created_at
    ) ON CONFLICT (chain_transaction_id) DO NOTHING;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.mirror_project_chain_transaction_compatibility() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.mirror_project_chain_transaction_compatibility() FROM PUBLIC;
GRANT ALL ON FUNCTION public.mirror_project_chain_transaction_compatibility() TO fiatless_runtime;

CREATE FUNCTION public.mirror_project_chain_transaction_role() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    INSERT INTO project_chain_transaction_roles (
        chain_transaction_id, blockchain_id, role, created_at
    ) VALUES (
        NEW.chain_transaction_id, NEW.blockchain_id,
        NEW.source, NEW.created_at
    ) ON CONFLICT (chain_transaction_id, role) DO NOTHING;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.mirror_project_chain_transaction_role() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.mirror_project_chain_transaction_role() FROM PUBLIC;
GRANT ALL ON FUNCTION public.mirror_project_chain_transaction_role() TO fiatless_runtime;

CREATE TABLE public.project_chain_transactions (
    chain_transaction_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    source character varying(16) NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT project_chain_transactions_source_check CHECK (((source)::text = ANY (ARRAY[('deposit'::character varying)::text, ('withdrawal'::character varying)::text, ('sweep'::character varying)::text, ('manual'::character varying)::text])))
);


ALTER TABLE public.project_chain_transactions OWNER TO fiatless_schema_owner;

COMMENT ON TABLE public.project_chain_transactions IS 'Project-scoped visibility projection for global protocol transactions.';

ALTER TABLE ONLY public.project_chain_transactions
    ADD CONSTRAINT project_chain_transactions_pkey PRIMARY KEY (chain_transaction_id);

CREATE INDEX idx_project_chain_transactions_listing ON public.project_chain_transactions USING btree (created_at DESC, chain_transaction_id DESC);

ALTER TABLE ONLY public.project_chain_transactions
    ADD CONSTRAINT fk_project_chain_transactions_transaction FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions(id, blockchain_id) ON DELETE RESTRICT;

CREATE TRIGGER project_chain_transactions_immutable BEFORE DELETE OR UPDATE ON public.project_chain_transactions FOR EACH ROW EXECUTE FUNCTION public.reject_project_chain_transaction_mutation();

CREATE TRIGGER project_chain_transactions_queue_late_work AFTER INSERT ON public.project_chain_transactions REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();

CREATE TRIGGER project_chain_transactions_role_mirror AFTER INSERT ON public.project_chain_transactions FOR EACH ROW EXECUTE FUNCTION public.mirror_project_chain_transaction_role();

CREATE TRIGGER project_chain_transaction_roles_compatibility_mirror AFTER INSERT ON public.project_chain_transaction_roles FOR EACH ROW EXECUTE FUNCTION public.mirror_project_chain_transaction_compatibility();

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.project_chain_transactions TO fiatless_runtime;

COMMENT ON TABLE public.project_chain_transaction_roles IS 'Append-only multi-role project visibility; compatibility project_chain_transactions rows remain.';

CREATE FUNCTION public.enforce_console_role_placeholder_label() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF current_user = 'fiatless_admin' THEN
        RAISE EXCEPTION 'the console may not write the label version 19 reserved for its role placeholders'
            USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END;
$$;


ALTER FUNCTION public.enforce_console_role_placeholder_label() OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.enforce_console_role_placeholder_label() FROM PUBLIC;

CREATE TRIGGER admin_roles_placeholder_label_guard BEFORE INSERT OR UPDATE ON public.admin_roles FOR EACH ROW WHEN (((new.label)::text = 'Seeded at version 19 from an existing account; the console fills the permissions on boot'::text)) EXECUTE FUNCTION public.enforce_console_role_placeholder_label();

COMMENT ON COLUMN public.admin_users.role IS 'The admin_roles row this account holds. Was a closed set of three literals until version 19; the grants behind the name are now data, in admin_roles.permissions.';

CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    unchanged public.withdrawals;
    outcome_changed BOOLEAN := FALSE;
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.source IS DISTINCT FROM OLD.source OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.destination_type IS DISTINCT FROM OLD.destination_type OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.destination_tag IS DISTINCT FROM OLD.destination_tag OR
       NEW.destination_memo IS DISTINCT FROM OLD.destination_memo OR
       NEW.fee_policy IS DISTINCT FROM OLD.fee_policy OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('confirmed', 'failed') AND NEW.status IN ('confirmed', 'failed') AND
       NEW.status <> OLD.status AND
       (NEW.status = 'confirmed' OR NEW.failure_code IN ('protocol_execution_failed', 'failed_by_operator')) THEN
        unchanged := NEW;
        unchanged.status := OLD.status;
        unchanged.failure_code := OLD.failure_code;
        unchanged.failure_message := OLD.failure_message;
        unchanged.failure_retryable := OLD.failure_retryable;
        unchanged.completed_at := OLD.completed_at;
        unchanged.updated_at := OLD.updated_at;
        outcome_changed := unchanged IS NOT DISTINCT FROM OLD AND (EXISTS (
            SELECT 1
              FROM public.outbound_canonical_reorg_cases AS reorg
              JOIN public.chain_transactions AS landed
                ON landed.id = reorg.chain_transaction_id
               AND landed.blockchain_id = reorg.blockchain_id
             WHERE reorg.withdrawal_id = OLD.id
               AND reorg.status IN ('open', 'reappeared')
               AND landed.state = 'confirmed'
               AND NEW.failure_code IS DISTINCT FROM 'failed_by_operator'
               AND public.withdrawal_transaction_outcome(OLD.id, landed.id) = (NEW.status = 'confirmed')) OR (
            -- A confirmed Tron payout a reorg took that can land no more, failed by the reorg case's door.
            NEW.failure_code = 'failed_by_operator' AND
            public.tron_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) AND EXISTS (
                SELECT 1
                  FROM public.outbound_canonical_reorg_cases AS reorg
                  JOIN public.chain_transactions AS reverted
                    ON reverted.id = reorg.chain_transaction_id
                   AND reverted.blockchain_id = reorg.blockchain_id
                 WHERE reorg.withdrawal_id = OLD.id
                   AND reorg.status IN ('open', 'operator_attention')
                   AND reorg.former_withdrawal_status = 'confirmed'
                   AND reverted.state = 'reverted')));
    END IF;

    IF OLD.status IN ('confirmed', 'failed', 'cancelled') AND NEW IS DISTINCT FROM OLD AND
       NOT outcome_changed THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    -- Only its reconciliation case, or proof another transaction took the nonce, ends an EVM payout's live nonce.
    IF OLD.status = 'signing' AND NEW.status IN ('queued', 'failed') AND
       public.evm_payout_holds_a_live_nonce(OLD.id) THEN
        RAISE EXCEPTION 'an EVM payout holding a live nonce cannot leave signing unsent: its reconciliation case ends it'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed')) OR
        -- Version 31: every account-model family proves its own absence. The
        -- three read different sidecars and are exclusive by construction, each
        -- requiring an intent of its own family.
        (OLD.status = 'broadcast' AND NEW.status = 'queued' AND (
         public.xrpl_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.solana_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.tron_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id))) OR
        -- A queued XRPL withdrawal may follow its own transaction onto the
        -- chain, and only the exact hash it signed.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.signed_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.tx_hash
                -- Migration 68's guard, reproduced. A reverted row is not a
                -- landing; dropping this here would silently widen the XRPL
                -- lane while adding the Bitcoin one.
                AND landed.state <> 'reverted'
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.protocol = 'xrpl'
                AND signed.tx_hash = NEW.tx_hash)) OR
        -- And so may a queued Bitcoin withdrawal, over any of its own intents:
        -- they all spend one reservation, so they name one payment.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.bitcoin_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.txid
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.txid = NEW.tx_hash
                AND landed.state <> 'reverted')) OR
        -- And over the confirmed transaction that spent its coins and paid its destination, which the spent-coins door
        -- confirms it on. With none the comparison is NULL, which would leave this whole test NULL and admit anything.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND
         COALESCE(NEW.tx_hash = public.bitcoin_payout_paid_by(OLD.id, OLD.blockchain_id), FALSE)) OR
        outcome_changed
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

ALTER TABLE public.withdrawals
    DROP CONSTRAINT withdrawals_status_check,
    DROP CONSTRAINT ck_withdrawals_terminal,
    DROP CONSTRAINT ck_withdrawals_prebroadcast,
    ADD CONSTRAINT withdrawals_status_check CHECK (((status)::text = ANY (ARRAY[('queued'::character varying)::text, ('signing'::character varying)::text, ('broadcast'::character varying)::text, ('confirming'::character varying)::text, ('confirmed'::character varying)::text, ('failed'::character varying)::text, ('cancelled'::character varying)::text]))),
    ADD CONSTRAINT ck_withdrawals_terminal CHECK (((((status)::text = ANY (ARRAY[('confirmed'::character varying)::text, ('failed'::character varying)::text, ('cancelled'::character varying)::text])) AND (completed_at IS NOT NULL)) OR (((status)::text <> ALL (ARRAY[('confirmed'::character varying)::text, ('failed'::character varying)::text, ('cancelled'::character varying)::text])) AND (completed_at IS NULL)))),
    ADD CONSTRAINT ck_withdrawals_prebroadcast CHECK ((((status)::text <> ALL (ARRAY[('queued'::character varying)::text, ('signing'::character varying)::text, ('cancelled'::character varying)::text])) OR ((chain_transaction_id IS NULL) AND (tx_hash IS NULL) AND (broadcast_at IS NULL))));

CREATE OR REPLACE FUNCTION public.validate_withdrawal_confirmation_project_link()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    linked_hash TEXT;
    linked_state VARCHAR(16);
    linked_succeeded BOOLEAN;
    linked_chain_code TEXT;
BEGIN
    IF NEW.status NOT IN ('confirming', 'confirmed') THEN
        RETURN NEW;
    END IF;

    SELECT transaction.tx_hash, transaction.state, transaction.succeeded, chain.code
      INTO linked_hash, linked_state, linked_succeeded, linked_chain_code
      FROM chain_transactions transaction
      JOIN blockchains blockchain ON blockchain.id = transaction.blockchain_id
      JOIN chains chain ON chain.id = blockchain.chain_id
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND OR linked_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'withdrawal transaction hash differs from linked chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND linked_state <> 'confirmed' THEN
        RAISE EXCEPTION 'confirmed withdrawal requires a confirmed chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND
       (linked_chain_code IN ('ethereum', 'bsc') OR linked_chain_code ~ '^evm-[1-9][0-9]*$') AND
       linked_succeeded IS DISTINCT FROM TRUE THEN
        RAISE EXCEPTION 'confirmed EVM withdrawal requires a successful receipt outcome'
            USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM project_chain_transaction_roles visibility
         WHERE visibility.chain_transaction_id = NEW.chain_transaction_id
           AND visibility.blockchain_id = NEW.blockchain_id
           AND visibility.role = 'withdrawal'
    ) THEN
        RAISE EXCEPTION 'withdrawal transaction has no visibility row with the withdrawal role'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.validate_evm_nonce_state_network()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    chain_code TEXT;
BEGIN
    SELECT chain.code
      INTO chain_code
      FROM blockchains blockchain
      JOIN chains chain ON chain.id = blockchain.chain_id
     WHERE blockchain.id = NEW.blockchain_id;
    IF NOT FOUND OR NOT (
        chain_code IN ('ethereum', 'bsc', 'tron', 'solana', 'xrpl') OR
        chain_code ~ '^evm-[1-9][0-9]*$' OR
        chain_code ~ '^tron-[a-z0-9-]+$' OR
        chain_code ~ '^solana-[a-z0-9-]+$' OR
        chain_code ~ '^xrpl-[a-z0-9-]+$'
    ) THEN
        RAISE EXCEPTION 'account nonce state requires a supported EVM, Tron, Solana or XRPL network'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.validate_project_asset_posting_reference()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    referenced_amount NUMERIC;
    referenced_direction VARCHAR(8);
    referenced_project UUID;
    withdrawal_asset UUID;
    withdrawal_transaction_id UUID;
    withdrawal_status VARCHAR(16);
    withdrawal_failure_code VARCHAR(100);
    withdrawal_destination TEXT;
    withdrawal_asset_standard VARCHAR(32);
    withdrawal_asset_decimals INTEGER;
    transaction_fee NUMERIC;
    transaction_raw_fee TEXT;
    transaction_state VARCHAR(16);
    transaction_succeeded BOOLEAN;
    transaction_sender TEXT;
    transaction_chain_code TEXT;
    signer_main_address TEXT;
    native_decimals INTEGER;
    expected_purpose VARCHAR(16);
    network_namespace TEXT;
    fee_event_kind TEXT;
    folds_case BOOLEAN;
    sender_proved BOOLEAN;
BEGIN
    CASE NEW.source_type
    WHEN 'chain_effect' THEN
        SELECT effect.amount,
               CASE WHEN effect.amount > 0 THEN 'credit' ELSE 'debit' END
          INTO referenced_amount, referenced_direction
          FROM chain_effects effect
          JOIN chain_events event
            ON event.id = effect.event_id
           AND event.blockchain_id = effect.blockchain_id
         WHERE effect.id = NEW.chain_effect_id
           AND effect.blockchain_id = NEW.blockchain_id
           AND effect.chain_asset_id = NEW.chain_asset_id
           AND event.status = 'canonical'
           AND event.finality IN ('confirmed', 'finalized');
        IF NOT FOUND OR abs(referenced_amount) IS DISTINCT FROM NEW.amount OR
           referenced_direction IS DISTINCT FROM NEW.direction THEN
            RAISE EXCEPTION 'chain-effect posting must match one canonical confirmed exact effect'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'withdrawal_settlement' THEN
        SELECT withdrawal.amount,
               withdrawal.chain_asset_id,
               withdrawal.chain_transaction_id,
               withdrawal.status,
               withdrawal.failure_code,
               withdrawal.destination_address,
               withdrawal_asset_definition.standard,
               withdrawal_asset_definition.decimals,
               transaction.fee,
               transaction.raw_fee,
               transaction.state,
               transaction.succeeded,
               transaction.sender_address,
               chain.code,
               signer.main_address
          INTO referenced_amount,
               withdrawal_asset,
               withdrawal_transaction_id,
               withdrawal_status,
               withdrawal_failure_code,
               withdrawal_destination,
               withdrawal_asset_standard,
               withdrawal_asset_decimals,
               transaction_fee,
               transaction_raw_fee,
               transaction_state,
               transaction_succeeded,
               transaction_sender,
               transaction_chain_code,
               signer_main_address
          FROM withdrawals withdrawal
          JOIN chain_transactions transaction
            ON transaction.id = withdrawal.chain_transaction_id
           AND transaction.blockchain_id = withdrawal.blockchain_id
          JOIN blockchains blockchain ON blockchain.id = withdrawal.blockchain_id
          JOIN chains chain ON chain.id = blockchain.chain_id
          JOIN chain_assets withdrawal_asset_definition
            ON withdrawal_asset_definition.id = withdrawal.chain_asset_id
           AND withdrawal_asset_definition.blockchain_id = withdrawal.blockchain_id
          LEFT JOIN chain_signer_bindings signer
            ON signer.blockchain_id = withdrawal.blockchain_id
         WHERE withdrawal.id = NEW.withdrawal_id
           AND withdrawal.blockchain_id = NEW.blockchain_id;
        IF NOT FOUND OR transaction_state <> 'confirmed' OR NEW.direction <> 'debit' THEN
            RAISE EXCEPTION 'withdrawal settlement requires one confirmed chain transaction debit'
                USING ERRCODE = '23514';
        END IF;
        IF NOT EXISTS (
            SELECT 1
              FROM project_chain_transaction_roles visibility
             WHERE visibility.chain_transaction_id = withdrawal_transaction_id
               AND visibility.blockchain_id = NEW.blockchain_id
               AND visibility.role = 'withdrawal'
        ) THEN
            RAISE EXCEPTION 'withdrawal settlement requires transaction visibility with the withdrawal role'
                USING ERRCODE = '23514';
        END IF;

        IF NEW.role = 'principal' THEN
            expected_purpose := 'principal';
            IF withdrawal_status <> 'confirmed' OR
               NEW.chain_asset_id IS DISTINCT FROM withdrawal_asset OR
               NEW.amount IS DISTINCT FROM referenced_amount THEN
                RAISE EXCEPTION 'withdrawal principal settlement must match one confirmed withdrawal asset and amount exactly'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_chain_code IN ('ethereum', 'bsc') OR
               transaction_chain_code ~ '^evm-[1-9][0-9]*$' THEN
                IF transaction_succeeded IS DISTINCT FROM TRUE OR
                   signer_main_address IS NULL OR
                   lower(transaction_sender) IS DISTINCT FROM lower(signer_main_address) OR
                   withdrawal_asset_standard NOT IN ('native', 'evm_erc20') THEN
                    RAISE EXCEPTION 'EVM principal settlement requires a successful bound-signer transaction'
                        USING ERRCODE = '23514';
                END IF;
                network_namespace := 'EVM';
            ELSE
                SELECT CASE identity.namespace WHEN 'eip155' THEN 'EVM' WHEN 'tron' THEN 'Tron'
                                               WHEN 'solana' THEN 'Solana' WHEN 'xrpl' THEN 'XRPL'
                                               WHEN 'bip122' THEN 'Bitcoin' END
                  INTO network_namespace
                  FROM public.chain_runtime_identities AS identity
                 WHERE identity.blockchain_id = NEW.blockchain_id;
            END IF;
            -- Every family pays by its transfer: its paired effects, a shortfall beside its incident, or a ruling.
            IF network_namespace IS NOT NULL AND
               NOT public.withdrawal_transfer_delivered(NEW.withdrawal_id, withdrawal_transaction_id) THEN
                RAISE EXCEPTION '% principal settlement requires exact canonical paired transfer effects', network_namespace
                    USING ERRCODE = '23514';
            END IF;
        ELSIF NEW.role = 'network_fee' THEN
            expected_purpose := 'network_fee';
            -- Resolve the network's FAMILY rather than refusing everything that
            -- is not EVM. The two legacy chain-code tests are kept so a network
            -- provisioned before runtime identities existed still settles.
            IF transaction_chain_code IN ('ethereum', 'bsc') OR
               transaction_chain_code ~ '^evm-[1-9][0-9]*$' THEN
                network_namespace := 'eip155';
            ELSE
                SELECT identity.namespace
                  INTO network_namespace
                  FROM public.chain_runtime_identities AS identity
                 WHERE identity.blockchain_id = NEW.blockchain_id
                   AND identity.activated_at <= clock_timestamp();
                IF NOT FOUND THEN
                    RAISE EXCEPTION
                        'withdrawal network-fee settlement requires a canonical runtime identity'
                        USING ERRCODE = '23514';
                END IF;
            END IF;

            -- Only EVM folds case. base58check and bech32 are case-significant,
            -- so lower() on them produces a string no valid address equals and the
            -- comparison below would match nothing -- refusing a correct
            -- settlement for a reason nobody could read off the error.
            folds_case := network_namespace = 'eip155';

            -- Which chains express a fee as its own EFFECT, and which cannot.
            --
            -- EVM, Tron and Solana each emit a <namespace>_transaction_fee event
            -- carrying a fee effect on the payer, so the exact-effect proof below
            -- applies and is worth keeping. Two chains have no such effect on a
            -- settled withdrawal, and neither omission is an oversight:
            --
            --   bip122  On a UTXO chain NO ADDRESS pays the fee. It is the
            --           difference between inputs and outputs and the miner takes
            --           it, so there is nobody to attribute an effect to.
            --   xrpl    A successful payment's sender delta is amount+fee as one
            --           balance change; a lone fee effect appears only on a
            --           tec-class FAILURE, which is not this path.
            --
            -- For those two the fee equality check further down is the whole
            -- proof, and it is a good one: it compares the posting against the fee
            -- the canonical scanner recorded on the transaction itself.
            fee_event_kind := CASE network_namespace
                WHEN 'eip155' THEN 'evm_transaction_fee'
                WHEN 'tron' THEN 'tron_transaction_fee'
                WHEN 'solana' THEN 'solana_transaction_fee'
                ELSE NULL
            END;

            -- WHO SENT IT, on a chain that may have no sender.
            --
            -- An account-model transaction names its sender, so proving the
            -- bound signer sent it is a string comparison. A UTXO transaction
            -- has N inputs and no single sender at all — the Bitcoin decoder
            -- leaves sender_address NULL deliberately, because inventing one
            -- would be a fiction — so that comparison can never succeed and
            -- every Bitcoin settlement would be refused.
            --
            -- What Bitcoin CAN prove is stronger: an immutable
            -- bitcoin_transaction_intents row says this system signed exactly
            -- this txid for exactly this withdrawal, and migration 42 ties that
            -- intent to the reservation whose outpoints the transaction spends.
            -- "We signed it" is a better fact than "the sender field matches".
            IF network_namespace = 'bip122' THEN
                sender_proved := EXISTS (
                    SELECT 1
                      FROM public.bitcoin_transaction_intents AS intent
                      JOIN public.chain_transactions AS spend
                        ON spend.id = withdrawal_transaction_id
                       AND spend.blockchain_id = NEW.blockchain_id
                     WHERE intent.withdrawal_id = NEW.withdrawal_id
                       AND intent.blockchain_id = NEW.blockchain_id
                       AND intent.txid = spend.tx_hash
                ) OR (
                    -- A restore lost the intent: a recovery matched the payout to this transfer, every coin of which
                    -- was the treasury's, so the treasury paid its whole fee.
                    EXISTS (
                        SELECT 1
                          FROM public.recovery_outflow_decisions AS decision
                         WHERE decision.withdrawal_id = NEW.withdrawal_id
                           AND decision.chain_transaction_id = withdrawal_transaction_id
                           AND decision.decision = 'payout'
                    ) AND NOT EXISTS (
                        SELECT 1
                          FROM public.chain_events AS event
                          JOIN public.chain_effects AS spent
                            ON spent.event_id = event.id
                           AND spent.blockchain_id = event.blockchain_id
                         WHERE event.chain_transaction_id = withdrawal_transaction_id
                           AND event.blockchain_id = NEW.blockchain_id
                           AND event.status = 'canonical'
                           AND spent.amount < 0
                           AND spent.address IS DISTINCT FROM signer_main_address
                    )
                );
            ELSE
                sender_proved := signer_main_address IS NOT NULL AND
                    (CASE WHEN folds_case THEN lower(transaction_sender)
                          ELSE transaction_sender END)
                    IS NOT DISTINCT FROM
                    (CASE WHEN folds_case THEN lower(signer_main_address)
                          ELSE signer_main_address END);
            END IF;

            -- A Tron success that moved nothing failed: its fee posts beside a failed payout.
            transaction_succeeded := public.withdrawal_transaction_outcome(NEW.withdrawal_id, withdrawal_transaction_id);
            IF NOT sender_proved OR
               transaction_succeeded IS NULL OR
               NOT (
                   (withdrawal_status = 'confirmed' AND transaction_succeeded = TRUE) OR
                   (withdrawal_status = 'failed' AND transaction_succeeded = FALSE AND
                    withdrawal_failure_code = 'protocol_execution_failed')
               ) THEN
                RAISE EXCEPTION 'fee settlement requires a bound-signer confirmed or protocol-failed receipt'
                    USING ERRCODE = '23514';
            END IF;
            SELECT asset.decimals
              INTO native_decimals
              FROM chain_assets asset
             WHERE asset.id = NEW.chain_asset_id
               AND asset.blockchain_id = NEW.blockchain_id
               AND asset.standard = 'native'
               AND asset.amount_model = 'atomic_integer';
            IF NOT FOUND THEN
                RAISE EXCEPTION 'withdrawal network-fee settlement must use the network native asset'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_fee IS NULL OR transaction_fee <= 0 OR
               NEW.amount IS DISTINCT FROM transaction_fee THEN
                RAISE EXCEPTION 'withdrawal network-fee posting must equal the linked confirmed transaction fee'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_raw_fee IS NULL OR length(transaction_raw_fee) > 78 OR
               transaction_raw_fee !~ '^(0|[1-9][0-9]*)$' THEN
                RAISE EXCEPTION 'linked transaction fee raw/display values are inconsistent'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_raw_fee::numeric IS DISTINCT FROM
               transaction_fee * power(10::numeric, native_decimals) THEN
                RAISE EXCEPTION 'linked transaction fee raw/display values are inconsistent'
                    USING ERRCODE = '23514';
            END IF;
            IF fee_event_kind IS NOT NULL AND NOT EXISTS (
                SELECT 1
                  FROM chain_events event
                  JOIN chain_effects effect
                    ON effect.event_id = event.id
                   AND effect.blockchain_id = event.blockchain_id
                 WHERE event.chain_transaction_id = withdrawal_transaction_id
                   AND event.blockchain_id = NEW.blockchain_id
                   AND event.status = 'canonical'
                   AND event.finality IN ('confirmed', 'finalized')
                   AND event.event_kind = fee_event_kind
                   AND effect.chain_asset_id = NEW.chain_asset_id
                   AND effect.kind = 'fee'
                   AND (CASE WHEN folds_case THEN lower(effect.address) ELSE effect.address END)
                       = (CASE WHEN folds_case THEN lower(signer_main_address)
                               ELSE signer_main_address END)
                   AND effect.amount = -transaction_fee
                   AND effect.raw_amount = '-' || transaction_raw_fee
            ) THEN
                RAISE EXCEPTION 'fee settlement requires the exact canonical signer fee effect'
                    USING ERRCODE = '23514';
            END IF;
        ELSIF NEW.role = 'rent' THEN
            expected_purpose := 'account_rent';
            IF withdrawal_status <> 'confirmed' OR
               transaction_succeeded IS DISTINCT FROM TRUE THEN
                RAISE EXCEPTION 'rent settlement requires a confirmed successful withdrawal'
                    USING ERRCODE = '23514';
            END IF;
            SELECT asset.decimals
              INTO native_decimals
              FROM chain_assets asset
             WHERE asset.id = NEW.chain_asset_id
               AND asset.blockchain_id = NEW.blockchain_id
               AND asset.standard = 'native'
               AND asset.amount_model = 'atomic_integer';
            IF NOT FOUND THEN
                RAISE EXCEPTION 'withdrawal rent settlement must use the network native asset'
                    USING ERRCODE = '23514';
            END IF;
            -- The intent this system signed must have funded the account (where a restore lost it, a recovery's match
            -- of the payout to this transfer), and the landed transaction must have paid what it posts: none where
            -- CreateIdempotent found the account open, the rest where an outsider funded its address first, more where
            -- the Rent sysvar rose; the consumed hold below bounds it.
            IF NOT EXISTS (
                SELECT 1
                  FROM public.solana_transaction_intents AS funded
                  JOIN public.signed_transaction_intents AS signed_intent
                    ON signed_intent.id = funded.signed_transaction_intent_id
                  JOIN public.chain_transactions AS landed
                    ON landed.id = withdrawal_transaction_id
                   AND landed.blockchain_id = signed_intent.blockchain_id
                   AND landed.tx_hash = signed_intent.tx_hash
                 WHERE funded.withdrawal_id = NEW.withdrawal_id
                   AND funded.blockchain_id = NEW.blockchain_id
                   AND funded.rent_lamports > 0
            ) AND NOT EXISTS (
                SELECT 1
                  FROM public.recovery_outflow_decisions AS decision
                 WHERE decision.withdrawal_id = NEW.withdrawal_id
                   AND decision.chain_transaction_id = withdrawal_transaction_id
                   AND decision.decision = 'payout'
            ) THEN
                RAISE EXCEPTION 'rent settlement requires the landed intent that funded the account'
                    USING ERRCODE = '23514';
            END IF;
            IF public.withdrawal_rent_charged(NEW.withdrawal_id, withdrawal_transaction_id)
               IS DISTINCT FROM NEW.amount THEN
                RAISE EXCEPTION 'rent settlement requires the landed transaction to have paid the rent'
                    USING ERRCODE = '23514';
            END IF;
        ELSE
            RAISE EXCEPTION 'unsupported withdrawal settlement posting role %', NEW.role
                USING ERRCODE = '23514';
        END IF;

        IF NOT EXISTS (
            SELECT 1
              FROM withdrawal_reservations reservation
             WHERE reservation.settlement_posting_id = NEW.id
               AND reservation.status = 'consumed'
               AND reservation.withdrawal_id = NEW.withdrawal_id
               AND reservation.project_asset_account_id = NEW.project_asset_account_id
               AND reservation.blockchain_id = NEW.blockchain_id
               AND reservation.chain_asset_id = NEW.chain_asset_id
               AND reservation.purpose = expected_purpose
               AND (
                   (expected_purpose = 'principal' AND reservation.amount = NEW.amount) OR
                   (expected_purpose = 'network_fee' AND (reservation.amount >= NEW.amount OR EXISTS (
                       SELECT 1
                         FROM public.treasury_incidents AS incident
                        WHERE incident.chain_transaction_id = withdrawal_transaction_id
                          AND incident.blockchain_id = NEW.blockchain_id
                          AND incident.chain_asset_id = NEW.chain_asset_id
                          AND incident.kind = 'fee_hold_overrun'
                          AND incident.amount = reservation.amount - NEW.amount))) OR
                   -- Rent posts what the landed transaction charged: the hold, less only where the hold names
                   -- that the rest went unspent, more only beside the incident naming the overrun.
                   (expected_purpose = 'account_rent' AND (
                       (reservation.amount = NEW.amount AND reservation.release_reason_code IS NULL) OR
                       (reservation.amount > NEW.amount AND
                        reservation.release_reason_code = 'rent_partially_charged') OR
                       (reservation.amount < NEW.amount AND reservation.release_reason_code IS NULL AND EXISTS (
                           SELECT 1
                             FROM public.treasury_incidents AS incident
                            WHERE incident.chain_transaction_id = withdrawal_transaction_id
                              AND incident.blockchain_id = NEW.blockchain_id
                              AND incident.chain_asset_id = NEW.chain_asset_id
                              AND incident.kind = 'rent_hold_overrun'
                              AND incident.amount = reservation.amount - NEW.amount))))
               )
        ) THEN
            RAISE EXCEPTION 'withdrawal settlement posting requires one matching consumed reservation'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'operator_adjustment' THEN
        PERFORM 1
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'operator adjustment requires an audit event'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'reversal' THEN
        SELECT original.amount,
               CASE WHEN original.direction = 'credit' THEN 'debit' ELSE 'credit' END
          INTO referenced_amount, referenced_direction
          FROM project_asset_postings original
         WHERE original.id = NEW.reverses_posting_id
           AND original.project_asset_account_id = NEW.project_asset_account_id;
        PERFORM 1
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND OR referenced_amount IS NULL OR referenced_amount IS DISTINCT FROM NEW.amount OR
           referenced_direction IS DISTINCT FROM NEW.direction THEN
            RAISE EXCEPTION 'reversal must exactly invert one posting and have audit provenance'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported project asset posting source %', NEW.source_type
            USING ERRCODE = '23514';
    END CASE;
    RETURN NEW;
END;
$function$;

CREATE FUNCTION public.evm_network_predates_identities(checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $_$
    SELECT EXISTS (
        SELECT 1
          FROM public.blockchains AS blockchain
          JOIN public.chains AS chain ON chain.id = blockchain.chain_id
         WHERE blockchain.id = checked_blockchain_id
           AND (chain.code IN ('ethereum', 'bsc') OR chain.code ~ '^evm-[1-9][0-9]*$'))
$_$;


ALTER FUNCTION public.evm_network_predates_identities(checked_blockchain_id uuid) OWNER TO fiatless_schema_owner;

REVOKE ALL ON FUNCTION public.evm_network_predates_identities(checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.evm_network_predates_identities(checked_blockchain_id uuid) TO fiatless_runtime;

CREATE OR REPLACE FUNCTION public.canonical_checkpoint_admits_spend(checked_blockchain_id uuid, required_revision bigint)
 RETURNS boolean
 LANGUAGE sql
 STABLE
 SET search_path TO 'pg_catalog', 'public'
AS $function$
    SELECT CASE
        WHEN public.evm_network_predates_identities(checked_blockchain_id)
          OR EXISTS (
                 SELECT 1
                   FROM public.chain_runtime_identities AS runtime
                  WHERE runtime.blockchain_id = checked_blockchain_id)
          OR EXISTS (
                 SELECT 1
                   FROM public.chain_sync_checkpoints AS typed_checkpoint
                  WHERE typed_checkpoint.blockchain_id = checked_blockchain_id
                    AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$')
        THEN (
            SELECT count(*)
              FROM public.chain_sync_checkpoints AS typed_checkpoint
             WHERE typed_checkpoint.blockchain_id = checked_blockchain_id
               AND typed_checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
        ) = 1 AND EXISTS (
            SELECT 1
              FROM public.chain_sync_checkpoints AS checkpoint
             WHERE checkpoint.blockchain_id = checked_blockchain_id
               AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$'
               AND checkpoint.allowlist_revision >= required_revision
               AND checkpoint.version > 0
               AND checkpoint.next_position > 0
               AND checkpoint.last_block_id IS NOT NULL
               AND checkpoint.last_block_hash IS NOT NULL
               AND btrim(checkpoint.last_block_hash) <> ''
               AND checkpoint.node_heads_observed_at IS NOT NULL
               AND checkpoint.last_successful_scan_at IS NOT NULL
               AND checkpoint.scanner_stale IS FALSE
               AND public.scanner_lag_within_confirmations(checkpoint.blockchain_id, checkpoint.scanner_lag)
               AND checkpoint.halted_at IS NULL
               AND checkpoint.halt_reason IS NULL
               AND checkpoint.last_error IS NULL)
        ELSE true
    END
$function$;

COMMIT;
