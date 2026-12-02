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

-- A network halted because this seed derives another treasury, or because its test network was reset, can start over:
-- every row of the network goes but its configuration, a changed seed's network is re-bound to this seed's treasury,
-- and the api's next start scans from the node's head. The rows are found in the catalog, so a table added later goes
-- with them unless it is configuration.

-- A purged payout's reference stays taken: a merchant's retry of it is refused, never sent again.
CREATE TABLE public.retired_payout_references (
    external_id character varying(255) NOT NULL,
    blockchain_id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    retired_at timestamp with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT retired_payout_references_pkey PRIMARY KEY (external_id)
);
ALTER TABLE public.retired_payout_references OWNER TO fiatless_schema_owner;
GRANT SELECT ON public.retired_payout_references TO fiatless_runtime;

CREATE FUNCTION public.refuse_retired_payout_reference() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM public.retired_payout_references WHERE external_id = NEW.external_id) THEN
        -- The reference's own constraint: the api answers it as the conflict it is.
        RAISE EXCEPTION 'external_id % named a payout of a network that started over', NEW.external_id
            USING ERRCODE = '23505', CONSTRAINT = 'uq_withdrawals_external_id';
    END IF;
    RETURN NEW;
END;
$$;
ALTER FUNCTION public.refuse_retired_payout_reference() OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.refuse_retired_payout_reference() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.refuse_retired_payout_reference() TO fiatless_runtime;

CREATE TRIGGER withdrawals_refuse_retired_reference BEFORE INSERT ON public.withdrawals
    FOR EACH ROW WHEN (NEW.external_id IS NOT NULL)
    EXECUTE FUNCTION public.refuse_retired_payout_reference();

-- Each table holding a network's data and the predicate on $1, the network, that finds its rows: every table carrying
-- blockchain_id or chain_asset_id, and every table whose foreign key reaches a row of one, but the configuration.
CREATE FUNCTION public.network_data_relations() RETURNS TABLE(relation text, predicate text)
    LANGUAGE plpgsql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    -- What makes the network itself: its listing, runtime identity, treasury binding and its history, the policies an
    -- operator set, and its custody root, whose derivation index never goes back, so no customer address is issued
    -- twice. The treasury's last readings go with the re-bind, which keeps them on the revision.
    configuration CONSTANT text[] := ARRAY[
        'asset_allowlist_revisions', 'chain_asset_states', 'chain_assets', 'chain_runtime_identities',
        'chain_signer_binding_revisions', 'chain_signer_bindings', 'chain_sweep_declines', 'chain_sweep_policies',
        'chain_sweep_switches', 'confirmation_policies', 'confirmation_policy_heads', 'evm_fee_policies',
        'retired_payout_references', 'treasury_custody', 'wallet_meta', 'xrpl_supported_issuers'];
    -- The root's customer addresses; its index 0 is the treasury, which the re-bind points at the new address.
    found jsonb := jsonb_build_object('wallets',
        '"index" <> 0 AND meta_id IN (SELECT meta.id FROM public.wallet_meta AS meta WHERE meta.blockchain_id = $1)');
    children text[] := '{}';
    added boolean := true;
    item record;
BEGIN
    FOR item IN
        SELECT c.relname,
               EXISTS (SELECT 1 FROM pg_attribute AS a
                        WHERE a.attrelid = c.oid AND a.attname = 'blockchain_id' AND NOT a.attisdropped) AS by_network
          FROM pg_class AS c
          JOIN pg_namespace AS n ON n.oid = c.relnamespace AND n.nspname = 'public'
         WHERE c.relkind = 'r' AND c.relname <> ALL (configuration)
           AND EXISTS (SELECT 1 FROM pg_attribute AS a
                        WHERE a.attrelid = c.oid AND a.attname IN ('blockchain_id', 'chain_asset_id')
                          AND NOT a.attisdropped)
    LOOP
        found := found || jsonb_build_object(item.relname, CASE WHEN item.by_network THEN 'blockchain_id = $1'
            ELSE 'chain_asset_id IN (SELECT asset.id FROM public.chain_assets AS asset WHERE asset.blockchain_id = $1)'
            END);
    END LOOP;
    -- Children, and their children: a row whose key names a row of the network is the network's.
    WHILE added LOOP
        added := false;
        FOR item IN
            SELECT DISTINCT child.relname
              FROM pg_constraint AS con
              JOIN pg_class AS child ON child.oid = con.conrelid
              JOIN pg_class AS parent ON parent.oid = con.confrelid
              JOIN pg_namespace AS n ON n.oid = child.relnamespace AND n.nspname = 'public'
             WHERE con.contype = 'f' AND (found ? parent.relname OR parent.relname = ANY (children))
               AND NOT found ? child.relname AND child.relname <> ALL (children)
               AND child.relname <> ALL (configuration)
        LOOP
            children := children || item.relname;
            added := true;
        END LOOP;
    END LOOP;
    -- A child's rows are those any of its keys names, built once every parent among them has its own predicate.
    WHILE cardinality(children) > 0 LOOP
        added := false;
        FOR item IN
            SELECT child.relname,
                   string_agg(format('(%s) IN (SELECT %s FROM public.%I WHERE %s)',
                       (SELECT string_agg(quote_ident(a.attname), ', ' ORDER BY k.ord)
                          FROM unnest(con.conkey) WITH ORDINALITY AS k(attnum, ord)
                          JOIN pg_attribute AS a ON a.attrelid = con.conrelid AND a.attnum = k.attnum),
                       (SELECT string_agg(quote_ident(a.attname), ', ' ORDER BY k.ord)
                          FROM unnest(con.confkey) WITH ORDINALITY AS k(attnum, ord)
                          JOIN pg_attribute AS a ON a.attrelid = con.confrelid AND a.attnum = k.attnum),
                       parent.relname, found ->> parent.relname), ' OR ' ORDER BY con.conname) AS predicate
              FROM pg_constraint AS con
              JOIN pg_class AS child ON child.oid = con.conrelid
              JOIN pg_class AS parent ON parent.oid = con.confrelid
             WHERE con.contype = 'f' AND child.relname = ANY (children) AND child.oid <> parent.oid
               AND (found ? parent.relname OR parent.relname = ANY (children))
             GROUP BY child.relname
            HAVING bool_and(found ? parent.relname)
        LOOP
            found := found || jsonb_build_object(item.relname, item.predicate);
            children := array_remove(children, item.relname);
            added := true;
        END LOOP;
        IF NOT added THEN
            RAISE EXCEPTION 'the foreign keys among % name each other', children USING ERRCODE = '55000';
        END IF;
    END LOOP;
    RETURN QUERY SELECT entry.key, entry.value FROM jsonb_each_text(found) AS entry ORDER BY entry.key;
END;
$$;
ALTER FUNCTION public.network_data_relations() OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.network_data_relations() FROM PUBLIC;

-- Removes every row of the network's data and answers how many each table lost. Every writer of those tables waits
-- until the transaction ends, so nothing lands between the refusal check and the last delete; their guards and the
-- rows they keep in step are off for this transaction alone, since every such row goes too. The root's history is
-- read again from the start; forget_custody drops the treasury's readings too, where no re-bind keeps them.
CREATE FUNCTION public.purge_network_data(target_network uuid, forget_custody boolean) RETURNS jsonb
    LANGUAGE plpgsql
    SECURITY DEFINER
    SET search_path TO 'pg_catalog', 'public'
    SET lock_timeout TO '10s'
    AS $$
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
     WHERE (key.resource_type = 'deposit_wallet'
            AND key.resource_id IN (SELECT id FROM public.deposit_wallets WHERE blockchain_id = target_network))
        OR (key.resource_type = 'withdrawal'
            AND key.resource_id IN (SELECT id FROM public.withdrawals WHERE blockchain_id = target_network));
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
           history_sync_failure_retryable = NULL, history_sync_completed_at = NULL, history_enrollment_attempts = 0,
           history_enrollment_error = NULL, history_enrollment_error_at = NULL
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
ALTER FUNCTION public.purge_network_data(uuid, boolean) OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.purge_network_data(uuid, boolean) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.purge_network_data(uuid, boolean) TO fiatless_runtime;

COMMIT;
