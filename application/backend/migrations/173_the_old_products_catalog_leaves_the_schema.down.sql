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

-- Rollback: version 172's catalog, from 171's pg_dump (172 changes none of these objects). A dropped column comes back
-- last in its table, as ADD COLUMN puts it. The lock and the evidence guard are the previous head's.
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

CREATE INDEX idx_chain_effects_wallet ON public.chain_effects USING btree (wallet_id) WHERE (wallet_id IS NOT NULL);
CREATE INDEX idx_blockchains_chain_id ON public.blockchains USING btree (chain_id);

ALTER TABLE public.blockchains ADD COLUMN logo_url text;
ALTER TABLE public.chains ADD COLUMN meta jsonb;
ALTER TABLE public.coins ADD COLUMN is_active boolean DEFAULT true NOT NULL;

ALTER TABLE public.project_asset_accounts
    DROP CONSTRAINT project_asset_accounts_status_check,
    ADD CONSTRAINT project_asset_accounts_status_check CHECK (((status)::text = ANY (ARRAY[('active'::character varying)::text, ('frozen'::character varying)::text, ('closed'::character varying)::text])));
CREATE OR REPLACE FUNCTION public.reject_project_asset_account_closure_v1()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF NEW.status = 'closed' AND (TG_OP = 'INSERT' OR OLD.status <> 'closed') THEN
        RAISE EXCEPTION 'project asset account closure is disabled in v1'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$function$;
ALTER FUNCTION public.reject_project_asset_account_closure_v1() OWNER TO fiatless_schema_owner;
COMMENT ON FUNCTION public.reject_project_asset_account_closure_v1() IS 'V1 reorg safety: durable project asset ledger accounts may be frozen and reopened, but may not newly enter the terminal closed state.';
REVOKE ALL ON FUNCTION public.reject_project_asset_account_closure_v1() FROM PUBLIC;
GRANT ALL ON FUNCTION public.reject_project_asset_account_closure_v1() TO fiatless_runtime;
CREATE TRIGGER project_asset_accounts_closure_disabled_v1 BEFORE INSERT OR UPDATE ON public.project_asset_accounts FOR EACH ROW EXECUTE FUNCTION public.reject_project_asset_account_closure_v1();

ALTER TABLE public.history_backfill_jobs ADD COLUMN job_protocol smallint DEFAULT 0 NOT NULL;
ALTER TABLE public.history_backfill_jobs
    ADD CONSTRAINT history_backfill_jobs_job_protocol_check CHECK ((job_protocol = ANY (ARRAY[0, 1]))),
    ADD CONSTRAINT ck_history_backfill_jobs_protocol CHECK ((((job_protocol = 0) AND (deposit_wallet_id IS NULL)) OR ((job_protocol = 1) AND (frozen_upper_boundary IS NOT NULL) AND (boundary_captured_at IS NOT NULL)))),
    ALTER COLUMN frozen_upper_boundary DROP NOT NULL,
    ALTER COLUMN boundary_captured_at DROP NOT NULL;
DROP INDEX public.idx_history_backfill_jobs_ready;
CREATE INDEX idx_history_backfill_jobs_ready ON public.history_backfill_jobs USING btree (blockchain_id, provider, stream, next_attempt_at, created_at, id) WHERE ((job_protocol = 1) AND ((status)::text = ANY (ARRAY[('pending'::character varying)::text, ('retry'::character varying)::text])));
CREATE UNIQUE INDEX uq_history_backfill_main_wallet_generation ON public.history_backfill_jobs USING btree (wallet_id, provider, stream, generation) WHERE ((deposit_wallet_id IS NULL) AND (job_protocol = 1));

CREATE TABLE public.blockchain_parses (
    blockchain_id uuid NOT NULL,
    last_block_number bigint,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);

ALTER TABLE public.blockchain_parses OWNER TO fiatless_schema_owner;

CREATE TABLE public.tokens (
    id uuid NOT NULL,
    coin_id uuid NOT NULL,
    contract_address character varying(255),
    type character varying(50),
    name character varying(255) NOT NULL,
    symbol character varying(50) NOT NULL,
    decimals integer NOT NULL,
    blockchain_id uuid NOT NULL,
    logo_url text,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);

ALTER TABLE public.tokens OWNER TO fiatless_schema_owner;

CREATE TABLE public.sweeping_sessions (
    id uuid NOT NULL,
    wallet_meta_id uuid NOT NULL,
    token_id uuid NOT NULL,
    min_amount_threshold numeric(38,18) NOT NULL,
    status character varying(50) DEFAULT 'PENDING'::character varying NOT NULL,
    meta jsonb,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);

ALTER TABLE public.sweeping_sessions OWNER TO fiatless_schema_owner;

CREATE TABLE public.sweeps (
    transaction_id uuid NOT NULL,
    sweeping_session_id uuid NOT NULL,
    error_message text,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);

ALTER TABLE public.sweeps OWNER TO fiatless_schema_owner;

CREATE TABLE public.transactions (
    id uuid NOT NULL,
    tx_id character varying(255) NOT NULL,
    type character varying(255) NOT NULL,
    token_id uuid NOT NULL,
    to_address character varying(255) NOT NULL,
    amount numeric(38,18) NOT NULL,
    fee numeric(38,18) NOT NULL,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);

ALTER TABLE public.transactions OWNER TO fiatless_schema_owner;

CREATE TABLE public.utxos (
    id uuid NOT NULL,
    transaction_id uuid NOT NULL,
    vout integer NOT NULL,
    scriptpubkeybytes bytea NOT NULL,
    address character varying(255) NOT NULL,
    amount numeric(38,18) NOT NULL,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);

ALTER TABLE public.utxos OWNER TO fiatless_schema_owner;

CREATE TABLE public.wallet_sync_cursors (
    id uuid NOT NULL,
    provider character varying(50) NOT NULL,
    stream character varying(50) NOT NULL,
    blockchain_id uuid NOT NULL,
    wallet_id uuid,
    wallet_address character varying(255) NOT NULL,
    token_id uuid,
    token_contract character varying(255),
    last_block_number bigint,
    last_block_timestamp bigint,
    last_tx_id character varying(255),
    last_page_token character varying(512),
    backfill_completed_at timestamp without time zone,
    last_synced_at timestamp without time zone,
    last_error text,
    created_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp without time zone DEFAULT CURRENT_TIMESTAMP NOT NULL
);

ALTER TABLE public.wallet_sync_cursors OWNER TO fiatless_schema_owner;

ALTER TABLE ONLY public.blockchain_parses
    ADD CONSTRAINT blockchain_parses_pkey PRIMARY KEY (blockchain_id);

ALTER TABLE ONLY public.sweeping_sessions
    ADD CONSTRAINT sweeping_sessions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.sweeps
    ADD CONSTRAINT sweeps_pkey PRIMARY KEY (transaction_id);

ALTER TABLE ONLY public.tokens
    ADD CONSTRAINT tokens_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.transactions
    ADD CONSTRAINT transactions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.utxos
    ADD CONSTRAINT utxos_pkey PRIMARY KEY (id);

ALTER TABLE ONLY public.wallet_sync_cursors
    ADD CONSTRAINT wallet_sync_cursors_pkey PRIMARY KEY (id);

CREATE INDEX idx_tokens_blockchain_id ON public.tokens USING btree (blockchain_id);

CREATE INDEX idx_tokens_coin_id ON public.tokens USING btree (coin_id);

CREATE INDEX idx_tokens_contract_address ON public.tokens USING btree (contract_address);

CREATE INDEX idx_tokens_symbol ON public.tokens USING btree (symbol);

CREATE INDEX idx_wallet_sync_cursors_blockchain ON public.wallet_sync_cursors USING btree (blockchain_id);

CREATE UNIQUE INDEX uq_tokens_blockchain_contract ON public.tokens USING btree (blockchain_id, COALESCE(contract_address, ''::character varying));

CREATE UNIQUE INDEX uq_tokens_id_blockchain ON public.tokens USING btree (id, blockchain_id);

CREATE UNIQUE INDEX uq_transactions_dedup ON public.transactions USING btree (tx_id, token_id, to_address, amount);

CREATE UNIQUE INDEX uq_wallet_sync_cursors_stream ON public.wallet_sync_cursors USING btree (provider, stream, blockchain_id, wallet_address, COALESCE(token_contract, ''::character varying));

ALTER TABLE ONLY public.blockchain_parses
    ADD CONSTRAINT blockchain_parses_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id);

ALTER TABLE ONLY public.sweeping_sessions
    ADD CONSTRAINT sweeping_sessions_token_id_fkey FOREIGN KEY (token_id) REFERENCES public.tokens(id);

ALTER TABLE ONLY public.sweeping_sessions
    ADD CONSTRAINT sweeping_sessions_wallet_meta_id_fkey FOREIGN KEY (wallet_meta_id) REFERENCES public.wallet_meta(id);

ALTER TABLE ONLY public.sweeps
    ADD CONSTRAINT sweeps_sweeping_session_id_fkey FOREIGN KEY (sweeping_session_id) REFERENCES public.sweeping_sessions(id);

ALTER TABLE ONLY public.sweeps
    ADD CONSTRAINT sweeps_transaction_id_fkey FOREIGN KEY (transaction_id) REFERENCES public.transactions(id);

ALTER TABLE ONLY public.tokens
    ADD CONSTRAINT tokens_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id);

ALTER TABLE ONLY public.tokens
    ADD CONSTRAINT tokens_coin_id_fkey FOREIGN KEY (coin_id) REFERENCES public.coins(id);

ALTER TABLE ONLY public.transactions
    ADD CONSTRAINT transactions_token_id_fkey FOREIGN KEY (token_id) REFERENCES public.tokens(id);

ALTER TABLE ONLY public.utxos
    ADD CONSTRAINT utxos_transaction_id_fkey FOREIGN KEY (transaction_id) REFERENCES public.transactions(id);

ALTER TABLE ONLY public.wallet_sync_cursors
    ADD CONSTRAINT wallet_sync_cursors_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id);

ALTER TABLE ONLY public.wallet_sync_cursors
    ADD CONSTRAINT wallet_sync_cursors_token_id_fkey FOREIGN KEY (token_id) REFERENCES public.tokens(id);

ALTER TABLE ONLY public.wallet_sync_cursors
    ADD CONSTRAINT wallet_sync_cursors_wallet_id_fkey FOREIGN KEY (wallet_id) REFERENCES public.wallets(id);

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.blockchain_parses TO fiatless_runtime;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.tokens TO fiatless_runtime;
GRANT SELECT ON TABLE public.tokens TO fiatless_admin;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.sweeping_sessions TO fiatless_runtime;
GRANT SELECT ON TABLE public.sweeping_sessions TO fiatless_admin;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.sweeps TO fiatless_runtime;
GRANT SELECT ON TABLE public.sweeps TO fiatless_admin;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.transactions TO fiatless_runtime;
GRANT SELECT ON TABLE public.transactions TO fiatless_admin;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.utxos TO fiatless_runtime;

GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.wallet_sync_cursors TO fiatless_runtime;

ALTER TABLE public.chain_assets ADD COLUMN legacy_token_id uuid;
ALTER TABLE ONLY public.chain_assets
    ADD CONSTRAINT chain_assets_legacy_token_id_key UNIQUE (legacy_token_id);
ALTER TABLE ONLY public.chain_assets
    ADD CONSTRAINT fk_chain_assets_legacy_token FOREIGN KEY (legacy_token_id, blockchain_id) REFERENCES public.tokens(id, blockchain_id) ON DELETE RESTRICT;
ALTER TABLE public.chain_assets
    DROP CONSTRAINT chain_assets_standard_check,
    ADD CONSTRAINT chain_assets_standard_check CHECK (((standard)::text = ANY (ARRAY[('native'::character varying)::text, ('evm_erc20'::character varying)::text, ('tron_trc10'::character varying)::text, ('tron_trc20'::character varying)::text, ('solana_spl'::character varying)::text, ('solana_token_2022'::character varying)::text, ('xrpl_issued'::character varying)::text, ('legacy_contract'::character varying)::text])));

CREATE OR REPLACE FUNCTION public.reject_chain_asset_identity_mutation()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'chain asset identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.id IS DISTINCT FROM NEW.id
        OR OLD.legacy_token_id IS DISTINCT FROM NEW.legacy_token_id
        OR OLD.blockchain_id IS DISTINCT FROM NEW.blockchain_id
        OR OLD.asset_key IS DISTINCT FROM NEW.asset_key
        OR OLD.standard IS DISTINCT FROM NEW.standard
        OR OLD.amount_model IS DISTINCT FROM NEW.amount_model
        OR OLD.decimals IS DISTINCT FROM NEW.decimals
        OR OLD.identity IS DISTINCT FROM NEW.identity
        OR OLD.registered_revision IS DISTINCT FROM NEW.registered_revision THEN
        RAISE EXCEPTION 'chain asset identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.enforce_history_backfill_deposit_wallet_identity()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF TG_OP = 'INSERT' AND NEW.job_protocol <> 1 THEN
        RAISE EXCEPTION 'new history jobs must use canonical protocol 1'
            USING ERRCODE = '23514';
    END IF;
    IF TG_OP = 'UPDATE' AND (
        NEW.job_protocol IS DISTINCT FROM OLD.job_protocol OR
        NEW.deposit_wallet_id IS DISTINCT FROM OLD.deposit_wallet_id
    ) THEN
        RAISE EXCEPTION 'history job protocol and deposit ownership are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.job_protocol = 0 THEN
        RETURN NEW;
    END IF;
    IF NEW.deposit_wallet_id IS NULL THEN
        IF NOT EXISTS (
            SELECT 1
            FROM wallets w
            JOIN wallet_meta meta ON meta.id = w.meta_id
            WHERE w.id = NEW.wallet_id
              AND meta.blockchain_id = NEW.blockchain_id
              AND w.address = meta.main_wallet
              AND w."index" = 0
        ) THEN
            RAISE EXCEPTION 'history job without a deposit wallet must be the network main wallet'
                USING ERRCODE = '23503';
        END IF;
        RETURN NEW;
    END IF;
    IF NOT EXISTS (
        SELECT 1
        FROM deposit_wallets deposit
        WHERE deposit.id = NEW.deposit_wallet_id
          AND deposit.blockchain_id = NEW.blockchain_id
          AND deposit.wallet_id = NEW.wallet_id
          AND deposit.status = 'active'
    ) THEN
        RAISE EXCEPTION 'history job deposit wallet is not the active attached legacy wallet'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.validate_history_backfill_job_asset_snapshot()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF NEW.job_protocol = 0 THEN
        RETURN NEW;
    END IF;
    IF NOT EXISTS (
        SELECT 1
        FROM history_backfill_job_assets snapshot
        WHERE snapshot.history_backfill_job_id = NEW.id
    ) THEN
        RAISE EXCEPTION 'history backfill job % has no immutable asset snapshot', NEW.id
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.rebind_chain_signer_binding(target_network uuid, new_profile text, new_scheme text, new_coin_type bigint, new_address text, new_path text, rebound_by text, rebind_reason text, audit_id uuid)
 RETURNS integer
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
AS $function$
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
$function$;

CREATE OR REPLACE FUNCTION public.lock_project_asset_posting_account()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    account_status VARCHAR(16);
BEGIN
    SELECT status
      INTO account_status
      FROM project_asset_accounts
     WHERE id = NEW.project_asset_account_id
       AND blockchain_id = NEW.blockchain_id
       AND chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'posting account identity does not match network/asset'
            USING ERRCODE = '23503';
    END IF;
    IF account_status = 'closed' THEN
        RAISE EXCEPTION 'closed project asset account cannot receive postings'
            USING ERRCODE = '23514';
    END IF;
    PERFORM validate_outbound_exact_asset_amount(
        NEW.chain_asset_id, NEW.blockchain_id, NEW.amount, NEW.raw_amount
    );
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.protect_project_asset_account()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
DECLARE
    posting_balance NUMERIC;
    reserved_balance NUMERIC;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'project asset accounts cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'project asset account identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'closed' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'closed project asset accounts are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'active' AND NEW.status IN ('frozen', 'closed')) OR
        (OLD.status = 'frozen' AND NEW.status IN ('active', 'closed'))
    ) THEN
        RAISE EXCEPTION 'invalid project asset account status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status THEN
        IF NEW.lock_version <> OLD.lock_version + 1 THEN
            RAISE EXCEPTION 'project asset account status transition must increment lock_version exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lock_version IS DISTINCT FROM OLD.lock_version THEN
        RAISE EXCEPTION 'project asset account lock_version may change only with status'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status = 'closed' THEN
        SELECT COALESCE((SELECT balance.posted FROM public.project_asset_account_balances AS balance
                          WHERE balance.project_asset_account_id = OLD.id), 0)
          INTO posting_balance;
        SELECT COALESCE(SUM(amount), 0)
          INTO reserved_balance
          FROM public.active_project_asset_holds
         WHERE project_asset_account_id = OLD.id;
        IF posting_balance <> 0 OR reserved_balance <> 0 THEN
            RAISE EXCEPTION 'project asset account must have zero posted and reserved balance before closing'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE VIEW public.wallet_asset_balances AS
SELECT
    wallet.id                          AS wallet_id,
    wallet.address                     AS address,
    meta.blockchain_id                 AS blockchain_id,
    asset.id                           AS chain_asset_id,
    asset.asset_key                    AS asset_key,
    asset.standard                     AS standard,
    asset.decimals                     AS decimals,
    coin.code                          AS coin_code,
    COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol,
    COALESCE(coin.name, token.name, asset.asset_key)     AS asset_name,
    COALESCE(coin.logo_url, token.logo_url)              AS logo_url,
    COALESCE(figure.confirmed_amount, 0) + COALESCE(gap.delta, 0) AS confirmed_amount,
    COALESCE(figure.pending_amount, 0)                   AS pending_amount,
    figure.transaction_count                             AS transaction_count,
    figure.last_activity_at                              AS last_activity_at,
    CASE WHEN figure.effects > 0 THEN history.status ELSE gap.history END AS history_sync_status,
    CASE WHEN figure.effects > 0 THEN COALESCE(history.status = 'completed', false)
         ELSE gap.history = 'completed' END              AS history_complete
  FROM public.wallets AS wallet
  JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  LEFT JOIN public.deposit_wallets AS deposit
    ON deposit.id = wallet.id AND deposit.wallet_id = wallet.id
   AND deposit.blockchain_id = meta.blockchain_id
  CROSS JOIN LATERAL (
    SELECT CASE WHEN deposit.id IS NOT NULL THEN deposit.history_sync_status
                WHEN wallet.address = meta.main_wallet THEN meta.history_sync_status
           END AS status
  ) AS history
  JOIN public.chain_assets AS asset ON asset.blockchain_id = meta.blockchain_id
 CROSS JOIN LATERAL (
       SELECT count(*) AS effects,
              SUM(effect.amount) FILTER (
                  WHERE event.status = 'canonical'
                    AND event.finality IN ('confirmed', 'finalized')
                    AND chain_tx.state = 'confirmed') AS confirmed_amount,
              SUM(effect.amount) FILTER (
                  WHERE event.status = 'canonical'
                    AND chain_tx.state IN ('detected', 'confirming')) AS pending_amount,
              count(DISTINCT chain_tx.id) FILTER (WHERE chain_tx.state <> 'reverted') AS transaction_count,
              max(event.event_time) FILTER (WHERE chain_tx.state <> 'reverted')       AS last_activity_at
         FROM (SELECT effect.event_id, effect.amount, effect.kind, effect.blockchain_id
                 FROM public.chain_effects AS effect
                WHERE effect.chain_asset_id = asset.id
                  AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(wallet.address)
                                            ELSE wallet.address END
               OFFSET 0) AS effect
        CROSS JOIN LATERAL (
              SELECT event.status, event.finality, event.event_time, event.chain_transaction_id, event.blockchain_id
                FROM public.chain_events AS event WHERE event.id = effect.event_id
              OFFSET 0) AS event
        CROSS JOIN LATERAL (
              SELECT chain_tx.id, chain_tx.state, chain_tx.blockchain_id
                FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id
              OFFSET 0) AS chain_tx
        WHERE effect.blockchain_id = meta.blockchain_id AND effect.kind IN ('balance_delta', 'fee')
          AND event.blockchain_id = effect.blockchain_id AND chain_tx.blockchain_id = event.blockchain_id
       ) AS figure
  CROSS JOIN LATERAL (
       SELECT sum(gap.delta) AS delta, max(credited.history_sync_status)::character varying AS history
         FROM public.deposit_gap_incidents AS gap
         JOIN public.deposit_wallets AS credited ON credited.id = gap.deposit_wallet_id
        WHERE credited.wallet_id = wallet.id AND gap.chain_asset_id = asset.id AND gap.status = 'credited'
       ) AS gap
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE figure.effects > 0 OR gap.delta IS NOT NULL;

CREATE OR REPLACE VIEW public.wallet_transactions AS
SELECT
    movement.wallet_id::text || ':' || movement.chain_asset_id::text || ':' || movement.chain_transaction_id::text AS id,
    movement.wallet_id,
    movement.chain_asset_id,
    movement.chain_transaction_id,
    movement.blockchain_id,
    chain_tx.tx_hash,
    chain_tx.state,
    chain_tx.current_confirmation_count,
    chain_tx.required_confirmation_count,
    chain_tx.remaining_confirmation_count,
    chain_tx.progress_percent,
    chain_tx.confirmation_mode,
    chain_tx.current_phase,
    chain_tx.target_phase,
    chain_tx.scanner_stale,
    chain_tx.sender_address,
    chain_tx.recipient_address,
    chain_tx.fee,
    chain_tx.confirmed_at,
    COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol,
    movement.amount            AS wallet_amount,
    movement.event_time,
    movement.block_position
  FROM public.wallet_movements AS movement
 CROSS JOIN LATERAL (
       SELECT chain_tx.tx_hash, chain_tx.state, chain_tx.current_confirmation_count,
              chain_tx.required_confirmation_count, chain_tx.remaining_confirmation_count, chain_tx.progress_percent,
              chain_tx.confirmation_mode, chain_tx.current_phase, chain_tx.target_phase, chain_tx.scanner_stale,
              chain_tx.sender_address, chain_tx.recipient_address, chain_tx.fee, chain_tx.confirmed_at
         FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = movement.chain_transaction_id
       OFFSET 0) AS chain_tx
  JOIN public.chain_assets AS asset ON asset.id = movement.chain_asset_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id;

CREATE OR REPLACE VIEW public.customer_payments AS
SELECT movement.wallet_id::text || ':' || movement.chain_asset_id::text || ':' || movement.chain_transaction_id::text AS id,
       deposit.id          AS deposit_wallet_id,
       deposit.external_id AS customer,
       deposit.address     AS deposit_address,
       deposit.blockchain_id, movement.chain_asset_id, movement.chain_transaction_id, payment.tx_hash,
       COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol,
       movement.amount,
       payment.state, payment.current_confirmation_count, payment.required_confirmation_count,
       payment.remaining_confirmation_count, payment.progress_percent, payment.confirmation_mode,
       payment.current_phase, payment.target_phase, payment.scanner_stale,
       payment.sender_address, movement.event_time, movement.block_position,
       payment.confirmed_at
  FROM public.wallet_movements AS movement
  -- The network is the deposit's (its wallet's): the movements' network index ANDed into each customer's movements
  -- read all of the network's once per customer on absent statistics.
  JOIN public.deposit_wallets AS deposit ON deposit.wallet_id = movement.wallet_id
  -- The customer's request of the asset by key, as the pending arm reads it: joined, statistics on one table of the
  -- join and none on the others read every request of the asset once per movement.
 CROSS JOIN LATERAL (
       SELECT requested.blockchain_id FROM public.deposit_wallet_requested_assets AS requested
        WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = movement.chain_asset_id
       OFFSET 0) AS requested
  JOIN public.chain_assets AS asset ON asset.id = movement.chain_asset_id
 CROSS JOIN LATERAL (
       SELECT payment.id, payment.blockchain_id, payment.tx_hash, payment.state, payment.current_confirmation_count,
              payment.required_confirmation_count, payment.remaining_confirmation_count, payment.progress_percent,
              payment.confirmation_mode, payment.current_phase, payment.target_phase, payment.scanner_stale,
              payment.sender_address, payment.confirmed_at
         FROM public.chain_transactions AS payment WHERE payment.id = movement.chain_transaction_id
       OFFSET 0) AS payment
 CROSS JOIN LATERAL (
       SELECT COALESCE((
		SELECT verdict.sent_by_own_wallet FROM own_spend_verdicts AS verdict
		 WHERE verdict.chain_transaction_id = payment.id AND verdict.chain_asset_id = asset.id
		   AND payment.state = 'confirmed'),
		((EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = payment.sender_address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(payment.sender_address))))
		OR (payment.sender_address IS NULL AND EXISTS (
			SELECT 1 FROM chain_events AS spent_event
			 CROSS JOIN LATERAL (
			       SELECT spent.address, spent.amount, spent.blockchain_id FROM chain_effects AS spent
			        WHERE spent.event_id = spent_event.id
			       OFFSET 0) AS spent
			 WHERE spent_event.chain_transaction_id = payment.id
			   AND spent.blockchain_id = spent_event.blockchain_id AND spent.amount < 0
			   AND (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spent.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spent.address))))))
		OR EXISTS (
			SELECT 1 FROM (
			       SELECT spent.address FROM chain_events AS spent_event
			        CROSS JOIN LATERAL (
			              SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
			                FROM chain_effects AS spent
			               WHERE spent.event_id = spent_event.id
			              OFFSET 0) AS spent
			        WHERE spent_event.chain_transaction_id = payment.id
			          AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = asset.id
			          AND spent_event.status <> 'orphaned'
			        GROUP BY spent.address
			       HAVING sum(spent.amount) < 0) AS spender
			 WHERE (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spender.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spender.address))))))) AS own
       OFFSET 0) AS judged
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE movement.amount > 0 AND requested.blockchain_id = deposit.blockchain_id
   AND payment.state NOT IN ('detected', 'confirming') AND NOT judged.own
UNION ALL
SELECT deposit.wallet_id::text || ':' || asset.id::text || ':' || payment.id::text,
       deposit.id, deposit.external_id, deposit.address,
       payment.blockchain_id, asset.id, payment.id, payment.tx_hash,
       COALESCE(coin.symbol, token.symbol, asset.asset_key), paid.amount,
       payment.state, payment.current_confirmation_count, payment.required_confirmation_count,
       payment.remaining_confirmation_count, payment.progress_percent, payment.confirmation_mode,
       payment.current_phase, payment.target_phase, payment.scanner_stale,
       payment.sender_address, paid.event_time, paid.block_position, payment.confirmed_at
  FROM public.chain_transactions AS payment
 CROSS JOIN LATERAL (
       SELECT moved.chain_asset_id, ((EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = payment.sender_address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(payment.sender_address))))
		OR (payment.sender_address IS NULL AND EXISTS (
			SELECT 1 FROM chain_events AS spent_event
			 CROSS JOIN LATERAL (
			       SELECT spent.address, spent.amount, spent.blockchain_id FROM chain_effects AS spent
			        WHERE spent.event_id = spent_event.id
			       OFFSET 0) AS spent
			 WHERE spent_event.chain_transaction_id = payment.id
			   AND spent.blockchain_id = spent_event.blockchain_id AND spent.amount < 0
			   AND (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spent.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spent.address))))))
		OR EXISTS (
			SELECT 1 FROM (
			       SELECT spent.address FROM chain_events AS spent_event
			        CROSS JOIN LATERAL (
			              SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
			                FROM chain_effects AS spent
			               WHERE spent.event_id = spent_event.id
			              OFFSET 0) AS spent
			        WHERE spent_event.chain_transaction_id = payment.id
			          AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = moved.chain_asset_id
			          AND spent_event.status <> 'orphaned'
			        GROUP BY spent.address
			       HAVING sum(spent.amount) < 0) AS spender
			 WHERE (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spender.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spender.address)))))) AS own
         FROM (SELECT DISTINCT effect.chain_asset_id
                 FROM public.chain_events AS event
                CROSS JOIN LATERAL (
                      SELECT effect.chain_asset_id FROM public.chain_effects AS effect WHERE effect.event_id = event.id
                      OFFSET 0) AS effect
                WHERE event.chain_transaction_id = payment.id) AS moved
       OFFSET 0) AS judged
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = payment.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = judged.chain_asset_id
 CROSS JOIN LATERAL (
       SELECT deposit.id AS deposit_wallet_id,
              COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) AS amount,
              max(event.event_time) AS event_time, max(event.block_position) AS block_position
         FROM (SELECT event.id, event.status, event.event_time, event.block_position, event.blockchain_id
                 FROM public.chain_events AS event WHERE event.chain_transaction_id = payment.id
               OFFSET 0) AS event
        CROSS JOIN LATERAL (
              SELECT effect.amount, effect.address, effect.chain_asset_id, effect.kind, effect.blockchain_id
                FROM public.chain_effects AS effect WHERE effect.event_id = event.id
              OFFSET 0) AS effect
        CROSS JOIN LATERAL (
              SELECT deposit.id, deposit.wallet_id, deposit.address, deposit.blockchain_id
                FROM public.deposit_wallets AS deposit WHERE lower(deposit.address) = lower(effect.address)
              OFFSET 0) AS deposit
        CROSS JOIN LATERAL (
              SELECT requested.blockchain_id FROM public.deposit_wallet_requested_assets AS requested
               WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = judged.chain_asset_id
              OFFSET 0) AS requested
        WHERE NOT judged.own AND event.blockchain_id = payment.blockchain_id
          AND effect.chain_asset_id = judged.chain_asset_id AND effect.kind IN ('balance_delta', 'fee')
          AND effect.blockchain_id = payment.blockchain_id
          AND deposit.blockchain_id = payment.blockchain_id AND deposit.wallet_id IS NOT NULL
          AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END
          AND requested.blockchain_id = deposit.blockchain_id
        GROUP BY deposit.id
       HAVING COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) > 0) AS paid
  JOIN public.deposit_wallets AS deposit ON deposit.id = paid.deposit_wallet_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE payment.state IN ('detected', 'confirming');

CREATE OR REPLACE VIEW public.deposit_gaps AS
SELECT gap.id, gap.blockchain_id, gap.deposit_wallet_id, deposit.external_id AS customer, gap.chain_asset_id,
       COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol, asset.decimals,
       gap.kind, gap.status, gap.position, gap.block_hash,
       gap.chain_balance, gap.ledger_balance, gap.delta,
       gap.detected_at, gap.last_seen_at, gap.closed_at,
       gap.credited_by, gap.credit_reason, gap.credit_tx_hash, gap.posting_id, gap.audit_event_id
  FROM public.deposit_gap_incidents AS gap
  JOIN public.deposit_wallets AS deposit ON deposit.id = gap.deposit_wallet_id
  JOIN public.chain_assets AS asset ON asset.id = gap.chain_asset_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id;

CREATE OR REPLACE VIEW public.treasury_funding_status AS
SELECT meta.blockchain_id, asset.id AS chain_asset_id,
       (network.wallet_id IS NOT NULL AND gate.opened_at IS NOT NULL) AS counted,
       CASE WHEN network.wallet_id IS NOT NULL THEN gate.opened_at END AS counted_since,
       CASE
           WHEN network.wallet_id IS NULL THEN 'family_off'
           WHEN gate.opened_at IS NOT NULL THEN NULL
           WHEN network.namespace = 'eip155' THEN 'needs_count'
           WHEN network.history_sync_status <> 'completed' OR NOT EXISTS (
               SELECT 1
                 FROM public.history_backfill_jobs AS walk
                 JOIN public.history_backfill_job_assets AS snapshot
                   ON snapshot.history_backfill_job_id = walk.id
                WHERE walk.wallet_id = network.wallet_id AND walk.deposit_wallet_id IS NULL
                  AND walk.job_protocol = 1 AND walk.status = 'completed'
                  AND snapshot.chain_asset_id = asset.id) THEN 'history_incomplete'
           WHEN network.namespace = 'xrpl' AND NOT EXISTS (
               SELECT 1
                 FROM public.xrpl_account_reserves AS reading
                 JOIN public.chain_assets AS xrp
                   ON xrp.blockchain_id = reading.blockchain_id AND xrp.standard = 'native'
                WHERE reading.blockchain_id = network.blockchain_id
                  AND reading.account_address = network.address
                  AND reading.xrp_balance_drops = (
                      SELECT COALESCE(sum(effect.amount), 0) * power(10::numeric, xrp.decimals)
                        FROM public.chain_effects AS effect
                        JOIN public.chain_events AS event
                          ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
                       WHERE effect.chain_asset_id = xrp.id
                         AND effect.address = reading.account_address
                         AND effect.kind IN ('balance_delta', 'fee')
                         AND event.status = 'canonical'
                         AND event.finality IN ('confirmed', 'finalized')
                         AND event.block_position <= reading.observed_ledger)) THEN 'history_unproven'
           WHEN refusal.refused_at IS NOT NULL THEN 'over_the_cap'
           ELSE 'catching_up'
       END AS reason
  FROM public.wallet_meta AS meta
  JOIN public.chain_assets AS asset ON asset.blockchain_id = meta.blockchain_id
  LEFT JOIN public.treasury_funding_networks AS network ON network.meta_id = meta.id
  LEFT JOIN public.treasury_funding_gates AS gate
    ON gate.blockchain_id = asset.blockchain_id AND gate.chain_asset_id = asset.id
  LEFT JOIN public.treasury_funding_refusals AS refusal
    ON refusal.blockchain_id = asset.blockchain_id AND refusal.chain_asset_id = asset.id;

COMMIT;
