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

-- Rollback: version 189's table with its rows, and what reads it. The evidence guard is the previous head's.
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

CREATE TABLE public.chain_asset_states (
    chain_asset_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    state character varying(32) NOT NULL,
    reason_code character varying(100),
    deposit_enabled boolean DEFAULT false NOT NULL,
    withdraw_enabled boolean DEFAULT false NOT NULL,
    verified_position bigint,
    verification jsonb DEFAULT '{}'::jsonb NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT chain_asset_states_check CHECK ((updated_at >= created_at)),
    CONSTRAINT chain_asset_states_state_check CHECK (((state)::text = ANY (ARRAY[('pending_validation'::character varying)::text, ('pending_backfill'::character varying)::text, ('active'::character varying)::text, ('quarantined'::character varying)::text, ('rejected'::character varying)::text]))),
    CONSTRAINT chain_asset_states_verification_check CHECK ((jsonb_typeof(verification) = 'object'::text)),
    CONSTRAINT chain_asset_states_verified_position_check CHECK ((verified_position >= 0)),
    CONSTRAINT ck_chain_asset_states_capabilities CHECK ((((state)::text = 'active'::text) OR ((NOT deposit_enabled) AND (NOT withdraw_enabled)))),
    CONSTRAINT ck_chain_asset_states_reason CHECK (((((state)::text = 'active'::text) AND (reason_code IS NULL)) OR (((state)::text <> 'active'::text) AND (reason_code IS NOT NULL) AND (btrim((reason_code)::text) <> ''::text)))),
    CONSTRAINT ck_chain_asset_states_verification CHECK ((((state)::text <> 'active'::text) OR (verified_position IS NOT NULL)))
);

ALTER TABLE public.chain_asset_states OWNER TO fiatless_schema_owner;

INSERT INTO public.chain_asset_states (
    chain_asset_id, blockchain_id, state, reason_code, deposit_enabled, withdraw_enabled, verified_position,
    verification, created_at, updated_at)
SELECT id, blockchain_id, state, reason_code, deposit_enabled, withdraw_enabled, verified_position, verification,
       created_at, updated_at
  FROM public.chain_assets;

ALTER TABLE ONLY public.chain_asset_states
    ADD CONSTRAINT chain_asset_states_pkey PRIMARY KEY (chain_asset_id);
ALTER TABLE ONLY public.chain_asset_states
    ADD CONSTRAINT uq_chain_asset_states_asset_blockchain UNIQUE (chain_asset_id, blockchain_id);
CREATE INDEX idx_chain_asset_states_listing ON public.chain_asset_states USING btree (blockchain_id, state, created_at DESC, chain_asset_id DESC);
ALTER TABLE ONLY public.chain_asset_states
    ADD CONSTRAINT fk_chain_asset_states_asset FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT;
CREATE TRIGGER chain_asset_states_console_notify AFTER INSERT OR UPDATE ON public.chain_asset_states FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();
GRANT SELECT,INSERT,DELETE,UPDATE ON TABLE public.chain_asset_states TO fiatless_runtime;

ALTER TABLE public.chain_sweep_policies
    DROP CONSTRAINT chain_sweep_policies_asset_fkey,
    ADD CONSTRAINT chain_sweep_policies_asset_fkey
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_asset_states(chain_asset_id, blockchain_id);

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
        'chain_signer_binding_revisions', 'chain_signer_bindings', 'chain_sweep_policies', 'chain_sweep_switches',
        'confirmation_policies', 'confirmation_policy_heads', 'evm_fee_policies', 'retired_payout_references',
        'treasury_custody', 'wallet_meta', 'xrpl_supported_issuers'];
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

CREATE OR REPLACE VIEW public.deposit_wallet_accepted_assets AS
SELECT requested.deposit_wallet_id, requested.blockchain_id, requested.chain_asset_id, requested.created_at
  FROM public.deposit_wallet_requested_assets AS requested
UNION ALL
SELECT deposit.id, deposit.blockchain_id, state.chain_asset_id, deposit.created_at
  FROM public.deposit_wallets AS deposit
  JOIN public.chain_asset_states AS state ON state.blockchain_id = deposit.blockchain_id
 WHERE deposit.accepts_all_assets AND state.state = 'active' AND state.deposit_enabled
   AND NOT EXISTS (SELECT 1 FROM public.deposit_wallet_requested_assets AS requested
                    WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = state.chain_asset_id);

CREATE OR REPLACE VIEW public.chain_asset_deployments AS
SELECT asset.id AS chain_asset_id, asset.coin_id, asset.blockchain_id, asset.standard, asset.decimals, asset.identity,
       state.state, state.deposit_enabled, state.withdraw_enabled,
       EXISTS (SELECT 1 FROM public.chain_sweep_policies AS policy
                WHERE policy.chain_asset_id = asset.id AND policy.blockchain_id = asset.blockchain_id
                  AND policy.enabled) AS sweep_enabled
  FROM public.chain_assets AS asset
  JOIN public.chain_asset_states AS state
    ON state.chain_asset_id = asset.id AND state.blockchain_id = asset.blockchain_id;

CREATE OR REPLACE FUNCTION public.validate_withdrawal_asset_and_amount()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    configured_model VARCHAR(32);
    configured_decimals INTEGER;
    configured_state VARCHAR(32);
    configured_withdraw BOOLEAN;
    integer_part TEXT;
    fraction_part TEXT;
    significant_digits TEXT;
    first_nonzero INTEGER;
    adjusted_exponent INTEGER;
BEGIN
    SELECT asset.amount_model,
           asset.decimals,
           state.state,
           -- A sweep moves an asset its enabled policy sweeps; a payout or a gas top-up one the treasury pays out.
           CASE WHEN NEW.kind = 'sweep' THEN EXISTS (
                    SELECT 1 FROM chain_sweep_policies AS policy
                     WHERE policy.chain_asset_id = asset.id AND policy.blockchain_id = asset.blockchain_id
                       AND policy.enabled)
                ELSE state.withdraw_enabled END
      INTO configured_model,
           configured_decimals,
           configured_state,
           configured_withdraw
      FROM chain_assets asset
      JOIN chain_asset_states state
        ON state.chain_asset_id = asset.id
       AND state.blockchain_id = asset.blockchain_id
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal asset does not belong to requested blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF configured_state <> 'active' OR NOT configured_withdraw THEN
        RAISE EXCEPTION 'withdrawal asset is not active for withdrawals'
            USING ERRCODE = '23514';
    END IF;

    IF configured_model = 'atomic_integer' THEN
        IF trunc(NEW.amount * power(10::numeric, configured_decimals))
           IS DISTINCT FROM NEW.amount * power(10::numeric, configured_decimals) THEN
            RAISE EXCEPTION 'withdrawal amount exceeds asset decimal precision'
                USING ERRCODE = '23514';
        END IF;
    ELSIF configured_model = 'xrpl_decimal' THEN
        integer_part := split_part(NEW.amount::text, '.', 1);
        fraction_part := CASE
            WHEN strpos(NEW.amount::text, '.') > 0 THEN split_part(NEW.amount::text, '.', 2)
            ELSE ''
        END;
        significant_digits := regexp_replace(
            rtrim(integer_part || fraction_part, '0'), '^0+', ''
        );
        IF length(significant_digits) = 0 OR length(significant_digits) > 16 THEN
            RAISE EXCEPTION 'XRPL issued amount exceeds canonical significant-digit range'
                USING ERRCODE = '23514';
        END IF;

        integer_part := ltrim(integer_part, '0');
        IF integer_part <> '' THEN
            adjusted_exponent := length(integer_part) - 1;
        ELSE
            first_nonzero := strpos(fraction_part, substr(significant_digits, 1, 1));
            adjusted_exponent := -first_nonzero;
        END IF;
        IF adjusted_exponent < -81 OR adjusted_exponent > 95 THEN
            RAISE EXCEPTION 'XRPL issued amount exceeds canonical exponent range'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported withdrawal amount model %', configured_model
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.validate_deposit_requested_asset_state()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    configured_state VARCHAR(32);
    configured_deposit BOOLEAN;
BEGIN
    SELECT state, deposit_enabled
      INTO configured_state, configured_deposit
      FROM chain_asset_states
     WHERE chain_asset_id = NEW.chain_asset_id
       AND blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'requested deposit asset does not belong to wallet blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF configured_state <> 'active' OR NOT configured_deposit THEN
        RAISE EXCEPTION 'requested deposit asset is not active for deposits'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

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

DROP TRIGGER chain_assets_console_notify ON public.chain_assets;
ALTER TABLE public.chain_assets
    DROP COLUMN state, DROP COLUMN reason_code, DROP COLUMN deposit_enabled, DROP COLUMN withdraw_enabled,
    DROP COLUMN verified_position, DROP COLUMN verification, DROP COLUMN updated_at;

COMMIT;
