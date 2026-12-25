-- Rule: starts a network over: deletes its rows table by table, children first, once no payout or sweep on it is
--   unfinished and no other network's row refers to them, and retires its payout references.
-- Mechanism: table lock: share row exclusive on every table it deletes from, so no writer adds a row meanwhile; the
--   triggers it must pass are switched off and on again inside the transaction.
-- Without it: a start-over could leave half a network behind, or let a retry reuse a payout reference.
CREATE OR REPLACE FUNCTION public.purge_network_data(target_network uuid, forget_custody boolean) RETURNS jsonb
    LANGUAGE plpgsql SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET lock_timeout TO '10s'
    AS $$
DECLARE
    -- What makes the network itself: its listing, runtime identity, treasury binding and its history, the policies an
    -- operator set, and its custody root, whose derivation index never goes back, so no customer address is issued
    -- twice. The treasury's last readings go with the re-bind, which keeps them on the revision.
    configuration CONSTANT text[] := ARRAY[
        'asset_allowlist_revisions', 'chain_assets', 'chain_runtime_identities', 'chain_signer_binding_revisions',
        'chain_signer_bindings', 'chain_sweep_policies', 'chain_sweep_switches', 'confirmation_policies',
        'confirmation_policy_heads', 'evm_fee_policies', 'retired_payout_references', 'treasury_custody', 'wallet_meta'];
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
    -- Every table with a network or an asset column but the configuration, and by name the tables with neither: one
    -- left out stops the start-over by its key. pending_own_spend_verdicts goes with its payments by its key's cascade.
    FOR entry IN
        SELECT c.relname::text AS relation,
               CASE WHEN bool_or(a.attname = 'blockchain_id') THEN 'blockchain_id = $1'
                    ELSE 'chain_asset_id IN (SELECT id FROM public.chain_assets WHERE blockchain_id = $1)'
               END AS predicate
          FROM pg_class AS c
          JOIN pg_attribute AS a ON a.attrelid = c.oid AND a.attname IN ('blockchain_id', 'chain_asset_id')
                                AND NOT a.attisdropped
         WHERE c.relnamespace = 'public'::regnamespace AND c.relkind = 'r' AND c.relname <> ALL (configuration)
         GROUP BY c.relname
        UNION ALL
        SELECT listed.relation, listed.predicate
          FROM (VALUES
              -- The root's customer addresses; its index 0 is the treasury, which the re-bind points elsewhere.
              ('wallets', 'derivation_index <> 0'
               ' AND meta_id IN (SELECT id FROM public.wallet_meta WHERE blockchain_id = $1)'),
              ('ledger_account_balances',
               'ledger_account_id IN (SELECT id FROM public.ledger_accounts WHERE blockchain_id = $1)'),
              ('deposit_balance_read_failures',
               'deposit_wallet_id IN (SELECT id FROM public.deposit_wallets WHERE blockchain_id = $1)'),
              ('repeated_payout_releases',
               'chain_transaction_id IN (SELECT id FROM public.chain_transactions WHERE blockchain_id = $1)'
               ' OR withdrawal_id IN (SELECT id FROM public.withdrawals WHERE blockchain_id = $1)'),
              ('outbound_canonical_reorg_posting_links',
               'case_id IN (SELECT id FROM public.outbound_canonical_reorg_cases WHERE blockchain_id = $1)'
               ' OR posting_id IN (SELECT id FROM public.ledger_postings WHERE blockchain_id = $1)')
          ) AS listed (relation, predicate)
         WHERE to_regclass('public.' || listed.relation) IS NOT NULL
         ORDER BY relation
    LOOP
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
$$;

COMMENT ON FUNCTION public.purge_network_data(target_network uuid, forget_custody boolean) IS
    'Rule: starts a network over: deletes its rows table by table, children first, once no payout or sweep on it is'
    ' unfinished and no other network''s row refers to them, and retires its payout references. Mechanism: table '
    'lock: share row exclusive on every table it deletes from, so no writer adds a row meanwhile; the triggers it '
    'must pass are switched off and on again inside the transaction. Without it: a start-over could leave half a '
    'network behind, or let a retry reuse a payout reference.';

REVOKE ALL ON FUNCTION public.purge_network_data(target_network uuid, forget_custody boolean) FROM PUBLIC;
GRANT ALL ON FUNCTION public.purge_network_data(target_network uuid, forget_custody boolean) TO fiatless_runtime;
