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

-- Rollback: the root's own copy of its treasury's address, from its wallet 0, and what read it. The evidence guard is the
-- previous head's.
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
        ELSIF relation = 'payout_approval_settings' THEN
            -- Configuration, not evidence: the rollback of the migration that made it drops it with its table.
            occupied := FALSE;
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

ALTER TABLE public.wallet_meta ADD COLUMN main_wallet character varying(255);
ALTER TABLE public.wallet_meta DISABLE TRIGGER USER;
UPDATE public.wallet_meta AS root SET main_wallet = main.address
  FROM public.wallets AS main WHERE main.meta_id = root.id AND main."index" = 0;
ALTER TABLE public.wallet_meta ENABLE TRIGGER USER;
ALTER TABLE public.wallet_meta ALTER COLUMN main_wallet SET NOT NULL;
CREATE UNIQUE INDEX uq_wallet_meta_blockchain_main_wallet ON public.wallet_meta USING btree (blockchain_id, main_wallet);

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
    coin.symbol::character varying     AS symbol,
    coin.name::character varying       AS asset_name,
    coin.logo_url                      AS logo_url,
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
 WHERE figure.effects > 0 OR gap.delta IS NOT NULL;

CREATE OR REPLACE VIEW public.treasury_funding_networks AS
 SELECT meta.blockchain_id,
    meta.id AS meta_id,
        CASE
            WHEN runtime.namespace::text = 'eip155'::text THEN lower(meta.main_wallet::text)::character varying
            ELSE meta.main_wallet
        END::character varying(255) AS address,
    meta.history_sync_status,
    treasury.id AS wallet_id,
    runtime.namespace
   FROM wallet_meta meta
     JOIN chain_runtime_identities runtime ON runtime.blockchain_id = meta.blockchain_id
     JOIN wallets treasury ON treasury.meta_id = meta.id AND treasury.address::text = meta.main_wallet::text AND treasury.index = 0
  WHERE (runtime.namespace IN ('tron', 'xrpl', 'solana', 'eip155') OR runtime.namespace::text = 'bip122'::text AND meta.main_wallet::text ~ '^(bc|tb|bcrt)1[qp]'::text) AND NOT (EXISTS ( SELECT 1
           FROM chain_signer_bindings binding
          WHERE binding.blockchain_id = meta.blockchain_id AND
                CASE
                    WHEN runtime.namespace::text = 'eip155'::text THEN lower(binding.main_address::text) <> lower(meta.main_wallet::text)
                    ELSE binding.main_address::text <> meta.main_wallet::text
                END));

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
                  AND job.status NOT IN ('completed', 'failed', 'cancelled')) THEN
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
               history_sync_failure_message = NULL,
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

CREATE OR REPLACE FUNCTION public.treasury_takes_root(source_type text, chain_effect_id uuid)
 RETURNS boolean
 LANGUAGE sql
 STABLE
 SET search_path TO 'pg_catalog', 'public'
 SET jit TO 'off'
 SET enable_seqscan TO 'off'
AS $function$
    SELECT source_type <> 'chain_effect' OR EXISTS (
        SELECT 1
          FROM public.chain_effects AS effect
          JOIN public.wallet_meta AS meta ON meta.blockchain_id = effect.blockchain_id
          JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
         WHERE effect.id = chain_effect_id
           AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(meta.main_wallet)
                                     ELSE meta.main_wallet END)
$function$;

CREATE OR REPLACE FUNCTION public.enforce_history_backfill_deposit_wallet_identity()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.deposit_wallet_id IS DISTINCT FROM OLD.deposit_wallet_id THEN
        RAISE EXCEPTION 'history job deposit ownership is immutable'
            USING ERRCODE = '55000';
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
        RAISE EXCEPTION 'history job deposit wallet is not an active deposit wallet'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$function$;

DROP TRIGGER chain_signer_bindings_recount_moved_treasury ON public.chain_signer_bindings;
DROP TRIGGER chain_signer_bindings_recount_treasury ON public.chain_signer_bindings;
DROP TRIGGER chain_signer_bindings_console_notify ON public.chain_signer_bindings;
DROP TRIGGER wallet_meta_console_notify_update ON public.wallet_meta;
CREATE TRIGGER wallet_meta_console_notify_update
    AFTER UPDATE OF main_wallet, history_sync_status, history_sync_failure_code,
                    history_sync_failure_message, history_sync_completed_at
    ON public.wallet_meta
    FOR EACH ROW
    WHEN ((OLD.main_wallet, OLD.history_sync_status, OLD.history_sync_failure_code,
           OLD.history_sync_failure_message, OLD.history_sync_completed_at)
          IS DISTINCT FROM
          (NEW.main_wallet, NEW.history_sync_status, NEW.history_sync_failure_code,
           NEW.history_sync_failure_message, NEW.history_sync_completed_at))
    EXECUTE FUNCTION public.notify_console_change();
CREATE TRIGGER wallet_meta_recount_treasury
    AFTER INSERT OR DELETE ON public.wallet_meta
    FOR EACH ROW EXECUTE FUNCTION public.recount_treasury_of_changed_network();
CREATE TRIGGER wallet_meta_recount_moved_treasury
    AFTER UPDATE OF blockchain_id, main_wallet ON public.wallet_meta
    FOR EACH ROW
    WHEN (OLD.blockchain_id IS DISTINCT FROM NEW.blockchain_id OR OLD.main_wallet IS DISTINCT FROM NEW.main_wallet)
    EXECUTE FUNCTION public.recount_treasury_of_changed_network();

COMMIT;
