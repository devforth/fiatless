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

-- Rollback: version 160's table, filled from the rows that are off. The evidence guard is the previous head's.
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

CREATE TABLE public.chain_sweep_declines (
    chain_asset_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    declined_by character varying(255) NOT NULL,
    decline_reason text NOT NULL,
    declined_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT chain_sweep_declines_pkey PRIMARY KEY (chain_asset_id),
    CONSTRAINT chain_sweep_declines_asset_fkey
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_asset_states (chain_asset_id, blockchain_id),
    CONSTRAINT ck_chain_sweep_declines_declined_by CHECK (btrim((declined_by)::text) <> ''),
    CONSTRAINT ck_chain_sweep_declines_reason CHECK (btrim(decline_reason) <> '')
);

ALTER TABLE public.chain_sweep_declines OWNER TO fiatless_schema_owner;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_sweep_declines TO fiatless_runtime;

INSERT INTO public.chain_sweep_declines (chain_asset_id, blockchain_id, declined_by, decline_reason, declined_at)
SELECT policy.chain_asset_id, policy.blockchain_id, policy.created_by, policy.change_reason, policy.updated_at
  FROM public.chain_sweep_policies AS policy
 WHERE NOT policy.enabled;

CREATE OR REPLACE FUNCTION public.network_data_relations()
 RETURNS TABLE(relation text, predicate text)
 LANGUAGE plpgsql
 STABLE
 SET search_path TO 'pg_catalog', 'public'
AS $function$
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
$function$;

COMMIT;
