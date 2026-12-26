-- Rule: moves a network's treasury to a new signer identity, only on a person's console decision of the last few
--   minutes, and only while no customer address came from the old seed, the ledger counts nothing there, no payout is
--   unfinished and no history walk of the old treasury runs; it records the revision and re-points the custody root.
-- Mechanism: row lock on the binding and the custody root, then the checks; only the console writes admin_console
--   audit rows.
-- Without it: a writer with the runtime's password could point a treasury at its own address, and the old seed's
--   addresses would keep receiving money the new seed can never move.
CREATE OR REPLACE FUNCTION public.rebind_chain_signer_binding(target_network uuid, new_profile text, new_scheme text, new_coin_type bigint, new_address text, new_path text, rebound_by text, rebind_reason text, audit_id uuid) RETURNS integer
    LANGUAGE plpgsql SECURITY DEFINER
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
    -- Newer than the binding, so one decision moves it once; now(), so a long purge before this never outlives it.
    IF NOT EXISTS (
        SELECT 1 FROM public.audit_events AS decision
         WHERE decision.target_type = 'blockchain' AND lower(decision.target_id) = target_network::text
           AND decision.action = 'admin_console.treasury.start_over' AND decision.actor_type = 'admin_user'
           AND decision.actor_id = rebound_by AND decision.after_state ->> 'reason' = rebind_reason
           AND decision.occurred_at > GREATEST(bound.activated_at, now() - interval '5 minutes')) THEN
        RAISE EXCEPTION 'network %''s treasury moves only on a person''s console decision of the last few minutes', target_network
            USING ERRCODE = '42501', CONSTRAINT = 'rebind_needs_a_console_decision';
    END IF;
    IF bound.signer_profile = new_profile AND bound.derivation_scheme = new_scheme AND bound.coin_type = new_coin_type
       AND bound.main_address = new_address AND bound.main_derivation_path = new_path THEN
        RAISE EXCEPTION 'the treasury is already bound to this identity'
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_changes_nothing';
    END IF;
    SELECT meta.id INTO root FROM public.wallet_meta AS meta WHERE meta.blockchain_id = target_network FOR UPDATE;
    -- The old seed's customer addresses would keep crediting money this seed can never sweep.
    IF EXISTS (SELECT 1 FROM public.deposit_wallets WHERE blockchain_id = target_network)
       OR EXISTS (SELECT 1 FROM public.wallets AS issued WHERE issued.meta_id = root AND issued.derivation_index <> 0) THEN
        RAISE EXCEPTION 'network % issued customer addresses from the bound seed', target_network
            USING ERRCODE = '55000', CONSTRAINT = 'rebind_refused_customer_addresses';
    END IF;
    -- A ledger that counts anything here counts it at the old treasury.
    IF EXISTS (SELECT 1 FROM public.ledger_postings WHERE blockchain_id = target_network) THEN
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
                WHERE main.meta_id = root AND main.derivation_index = 0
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
         WHERE main.meta_id = root AND main.derivation_index = 0;
        -- No trigger follows a wallet's address: only this moves one.
        PERFORM public.recount_wallet_movements_of_wallets(ARRAY(
            SELECT main.id FROM public.wallets AS main WHERE main.meta_id = root AND main.derivation_index = 0));
    END IF;
    DELETE FROM public.treasury_custody WHERE blockchain_id = target_network;
    RETURN next_revision;
END;
$$;

COMMENT ON FUNCTION public.rebind_chain_signer_binding(target_network uuid, new_profile text, new_scheme text, new_coin_type bigint, new_address text, new_path text, rebound_by text, rebind_reason text, audit_id uuid) IS
    'Rule: moves a network''s treasury to a new signer identity, only on a person''s console decision of the last '
    'few minutes, and only while no customer address came from the old seed, the ledger counts nothing there, no '
    'payout is unfinished and no history walk of the old treasury runs; it records the revision and re-points the '
    'custody root. Mechanism: row lock on the binding and the custody root, then the checks; only the console '
    'writes admin_console audit rows. Without it: a writer with the runtime''s password could point a treasury at '
    'its own address, and the old seed''s addresses would keep receiving money the new seed can never move.';

REVOKE ALL ON FUNCTION public.rebind_chain_signer_binding(target_network uuid, new_profile text, new_scheme text, new_coin_type bigint, new_address text, new_path text, rebound_by text, rebind_reason text, audit_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.rebind_chain_signer_binding(target_network uuid, new_profile text, new_scheme text, new_coin_type bigint, new_address text, new_path text, rebound_by text, rebind_reason text, audit_id uuid) TO fiatless_runtime;
