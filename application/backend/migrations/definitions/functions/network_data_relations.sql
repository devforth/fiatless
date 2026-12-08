-- Rule: lists the tables that hold a network's rows and the predicate that finds them, children before parents,
--   from the foreign keys themselves.
-- Mechanism: read only: the plan purge_network_data deletes by.
-- Without it: a network's start-over could miss rows a table added later holds, or fail on a key cycle.
CREATE OR REPLACE FUNCTION public.network_data_relations() RETURNS TABLE(relation text, predicate text)
    LANGUAGE plpgsql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    -- What makes the network itself: its listing, runtime identity, treasury binding and its history, the policies an
    -- operator set, and its custody root, whose derivation index never goes back, so no customer address is issued
    -- twice. The treasury's last readings go with the re-bind, which keeps them on the revision.
    configuration CONSTANT text[] := ARRAY[
        'asset_allowlist_revisions', 'chain_assets', 'chain_runtime_identities', 'chain_signer_binding_revisions',
        'chain_signer_bindings', 'chain_sweep_policies', 'chain_sweep_switches', 'confirmation_policies',
        'confirmation_policy_heads', 'evm_fee_policies', 'retired_payout_references', 'treasury_custody', 'wallet_meta',
        'xrpl_supported_issuers'];
    -- The root's customer addresses; its index 0 is the treasury, which the re-bind points at the new address.
    found jsonb := jsonb_build_object('wallets',
        'derivation_index <> 0 AND meta_id IN (SELECT meta.id FROM public.wallet_meta AS meta WHERE meta.blockchain_id = $1)');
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

COMMENT ON FUNCTION public.network_data_relations() IS
    'Rule: lists the tables that hold a network''s rows and the predicate that finds them, children before parents,'
    ' from the foreign keys themselves. Mechanism: read only: the plan purge_network_data deletes by. Without it: a'
    ' network''s start-over could miss rows a table added later holds, or fail on a key cycle.';

REVOKE ALL ON FUNCTION public.network_data_relations() FROM PUBLIC;
