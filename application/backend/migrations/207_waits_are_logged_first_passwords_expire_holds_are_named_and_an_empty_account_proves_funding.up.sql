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

-- An enrollment that waits on its network names why in the log and the history task's pass, not on the wallet row.
CREATE OR REPLACE FUNCTION public.purge_network_data(target_network uuid, forget_custody boolean)
 RETURNS jsonb
 LANGUAGE plpgsql
 SECURITY DEFINER
 SET search_path TO 'pg_catalog', 'public'
 SET lock_timeout TO '10s'
AS $function$
DECLARE
    pending jsonb := '{}';
    removed jsonb := '{}';
    switched text[] := '{}';
    progressed boolean;
    gone bigint;
    entry record;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM public.blockchains WHERE id = target_network) THEN
        RAISE EXCEPTION 'no network %', target_network USING ERRCODE = '55000', CONSTRAINT = 'start_over_no_network';
    END IF;
    FOR entry IN SELECT * FROM public.network_data_relations() LOOP
        EXECUTE format('LOCK TABLE public.%I IN SHARE ROW EXCLUSIVE MODE', entry.relation);
        pending := pending || jsonb_build_object(entry.relation, entry.predicate);
    END LOOP;
    IF EXISTS (SELECT 1 FROM public.withdrawals
                WHERE blockchain_id = target_network AND status NOT IN ('confirmed', 'failed'))
       OR EXISTS (SELECT 1 FROM public.bitcoin_sweep_runs
                   WHERE blockchain_id = target_network AND status NOT IN ('confirmed', 'failed')) THEN
        RAISE EXCEPTION 'a payout or sweep on network % is not finished', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'start_over_refused_payout_in_flight';
    END IF;
    INSERT INTO public.retired_payout_references (external_id, blockchain_id, withdrawal_id)
    SELECT payout.external_id, payout.blockchain_id, payout.id FROM public.withdrawals AS payout
     WHERE payout.blockchain_id = target_network AND payout.external_id IS NOT NULL;
    -- A replay must not hand out an address or a payout that is gone.
    DELETE FROM public.idempotency_keys AS key
     WHERE key.resource_id IN (SELECT id FROM public.deposit_wallets WHERE blockchain_id = target_network)
        OR key.resource_id IN (SELECT id FROM public.withdrawals WHERE blockchain_id = target_network);
    FOR entry IN
        SELECT c.relname, t.tgname
          FROM pg_trigger AS t
          JOIN pg_class AS c ON c.oid = t.tgrelid
          JOIN pg_namespace AS n ON n.oid = c.relnamespace AND n.nspname = 'public'
         WHERE NOT t.tgisinternal AND t.tgenabled = 'O' AND pending ? c.relname
         ORDER BY c.relname, t.tgname
    LOOP
        EXECUTE format('ALTER TABLE public.%I DISABLE TRIGGER %I', entry.relname, entry.tgname);
        switched := switched || ARRAY[entry.relname, entry.tgname];
    END LOOP;
    -- Children before parents, found by the foreign keys themselves: a table still referenced waits for a later round.
    LOOP
        progressed := false;
        FOR entry IN SELECT * FROM jsonb_each_text(pending) ORDER BY key LOOP
            BEGIN
                EXECUTE format('DELETE FROM public.%I WHERE %s', entry.key, entry.value) USING target_network;
                GET DIAGNOSTICS gone = ROW_COUNT;
                pending := pending - entry.key;
                progressed := true;
                IF gone > 0 THEN
                    removed := removed || jsonb_build_object(entry.key, gone);
                END IF;
            EXCEPTION WHEN foreign_key_violation OR restrict_violation THEN
                NULL;
            END;
        END LOOP;
        EXIT WHEN pending = '{}';
        IF NOT progressed THEN
            RAISE EXCEPTION 'rows of network % are still referenced from %', target_network,
                (SELECT string_agg(key, ', ') FROM jsonb_object_keys(pending) AS key)
                USING ERRCODE = '55000', CONSTRAINT = 'start_over_rows_still_referenced';
        END IF;
    END LOOP;
    FOR i IN 1 .. coalesce(array_length(switched, 1), 0) / 2 LOOP
        EXECUTE format('ALTER TABLE public.%I ENABLE TRIGGER %I', switched[2 * i - 1], switched[2 * i]);
    END LOOP;
    UPDATE public.wallet_meta
       SET history_sync_status = 'pending', history_sync_failure_code = NULL, history_sync_failure_message = NULL,
           history_sync_completed_at = NULL, history_enrollment_attempts = 0
     WHERE blockchain_id = target_network;
    IF forget_custody THEN
        DELETE FROM public.treasury_custody WHERE blockchain_id = target_network;
        GET DIAGNOSTICS gone = ROW_COUNT;
        IF gone > 0 THEN
            removed := removed || jsonb_build_object('treasury_custody', gone);
        END IF;
    END IF;
    RETURN removed;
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
           SET history_sync_status = 'pending', history_sync_failure_code = NULL, history_sync_failure_message = NULL,
               history_sync_completed_at = NULL, history_enrollment_attempts = 0
         WHERE id = root;
        UPDATE public.wallets AS main SET address = new_address, derivation_path = new_path
         WHERE main.meta_id = root AND main."index" = 0;
    END IF;
    DELETE FROM public.treasury_custody WHERE blockchain_id = target_network;
    RETURN next_revision;
END;
$function$;

ALTER TABLE public.wallet_meta
    DROP CONSTRAINT ck_wallet_meta_history_enrollment_error,
    DROP COLUMN history_enrollment_error,
    DROP COLUMN history_enrollment_error_at;
ALTER TABLE public.deposit_wallets
    DROP CONSTRAINT ck_deposit_wallets_history_enrollment_error,
    DROP COLUMN history_enrollment_error,
    DROP COLUMN history_enrollment_error_at;

-- The password the console printed at its first start signs in until this time; a start after it, while no account
-- holds a password of its own, prints a new one (admin-app bootstrapAdmin.ts).
ALTER TABLE public.admin_users ADD COLUMN first_password_expires_at timestamp with time zone;
COMMENT ON COLUMN public.admin_users.first_password_expires_at IS
    'When the password the console printed at its first start stops signing in; NULL for a password nobody printed.';

-- The console reaches it through version 8's table grant, as it does version 199's column; the runtime never does.
DO $proof$
BEGIN
    IF NOT has_column_privilege('fiatless_admin', 'public.admin_users', 'first_password_expires_at', 'SELECT')
       OR NOT has_column_privilege('fiatless_admin', 'public.admin_users', 'first_password_expires_at', 'INSERT')
       OR NOT has_column_privilege('fiatless_admin', 'public.admin_users', 'first_password_expires_at', 'UPDATE') THEN
        RAISE EXCEPTION 'fiatless_admin cannot read and write public.admin_users.first_password_expires_at'
            USING ERRCODE = '42501';
    END IF;
    -- A list of privileges is true when any one of them is held.
    IF has_column_privilege('fiatless_runtime', 'public.admin_users', 'first_password_expires_at',
                            'SELECT, INSERT, UPDATE, REFERENCES') THEN
        RAISE EXCEPTION 'fiatless_runtime holds a privilege on public.admin_users.first_password_expires_at'
            USING ERRCODE = '42501';
    END IF;
END;
$proof$;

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
                  AND walk.status = 'completed'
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
                         AND event.block_position <= reading.observed_ledger))
               -- An account the validated ledger never held (actNotFound) reads 0 in custody: its walk sums to 0 there.
               AND NOT EXISTS (
               SELECT 1
                 FROM public.treasury_custody AS absent
                 JOIN public.chain_assets AS xrp
                   ON xrp.id = absent.chain_asset_id AND xrp.blockchain_id = absent.blockchain_id
                  AND xrp.standard = 'native'
                WHERE absent.blockchain_id = network.blockchain_id
                  AND absent.source = 'node' AND absent.treasury_balance = 0
                  AND (SELECT COALESCE(sum(effect.amount), 0)
                         FROM public.chain_effects AS effect
                         JOIN public.chain_events AS event
                           ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
                        WHERE effect.chain_asset_id = xrp.id
                          AND effect.address = network.address
                          AND effect.kind IN ('balance_delta', 'fee')
                          AND event.status = 'canonical'
                          AND event.finality IN ('confirmed', 'finalized')
                          AND event.block_position <= absent.position) = 0) THEN 'history_unproven'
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

-- The transfers made outside Fiatless that hold a queued payout: the Send anyway door's list, and the payout page's,
-- which the console reads as its own role. Each pays what public.payout_repeats_outflow asks, and is not released.
CREATE FUNCTION public.payout_held_by(p_withdrawal_id uuid)
    RETURNS TABLE(incident_id uuid, chain_transaction_id uuid, tx_hash text)
    LANGUAGE sql STABLE SECURITY DEFINER
    SET search_path TO 'pg_catalog'
    AS $function$
    SELECT incident.id, incident.chain_transaction_id, landed.tx_hash
      FROM public.withdrawals AS withdrawal
      JOIN public.treasury_incidents AS incident
        ON incident.blockchain_id = withdrawal.blockchain_id
       AND incident.chain_asset_id = withdrawal.chain_asset_id
       AND incident.kind IN ('outside_outflow', 'reserved_input_spent', 'failed_payout_landed')
       AND NOT incident.paid_no_payout
      JOIN public.chain_transactions AS landed ON landed.id = incident.chain_transaction_id
     WHERE withdrawal.id = p_withdrawal_id
       AND public.withdrawal_transfer_movement(withdrawal.id, incident.chain_transaction_id) = 'paid'
       AND NOT EXISTS (
           SELECT 1 FROM public.repeated_payout_releases AS released
            WHERE released.withdrawal_id = withdrawal.id
              AND released.chain_transaction_id = incident.chain_transaction_id)
     ORDER BY landed.tx_hash, incident.id
$function$;

REVOKE ALL ON FUNCTION public.payout_held_by(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.payout_held_by(uuid) TO fiatless_runtime, fiatless_admin;

COMMIT;
