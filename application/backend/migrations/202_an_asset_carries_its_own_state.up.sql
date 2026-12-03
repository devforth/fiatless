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

-- An asset carries its own state: one row, one key. What makes its identity stays immutable, each column by name; its
-- state, capabilities and verification change.
ALTER TABLE public.chain_assets
    ADD COLUMN state character varying(32),
    ADD COLUMN reason_code character varying(100),
    ADD COLUMN deposit_enabled boolean DEFAULT false NOT NULL,
    ADD COLUMN withdraw_enabled boolean DEFAULT false NOT NULL,
    ADD COLUMN verified_position bigint,
    ADD COLUMN verification jsonb DEFAULT '{}'::jsonb NOT NULL,
    ADD COLUMN updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL;
UPDATE public.chain_assets AS asset
   SET state = kept.state, reason_code = kept.reason_code, deposit_enabled = kept.deposit_enabled,
       withdraw_enabled = kept.withdraw_enabled, verified_position = kept.verified_position,
       verification = kept.verification, updated_at = kept.updated_at
  FROM public.chain_asset_states AS kept
 WHERE kept.chain_asset_id = asset.id AND kept.blockchain_id = asset.blockchain_id;
ALTER TABLE public.chain_assets
    ALTER COLUMN state SET NOT NULL,
    ADD CONSTRAINT chain_assets_state_check CHECK (state IN ('pending_validation', 'pending_backfill', 'active', 'quarantined', 'rejected')),
    ADD CONSTRAINT chain_assets_verification_check CHECK (jsonb_typeof(verification) = 'object'),
    ADD CONSTRAINT chain_assets_verified_position_check CHECK (verified_position >= 0),
    ADD CONSTRAINT chain_assets_updated_at_check CHECK (updated_at >= created_at),
    ADD CONSTRAINT ck_chain_assets_capabilities CHECK (state = 'active' OR (NOT deposit_enabled AND NOT withdraw_enabled)),
    ADD CONSTRAINT ck_chain_assets_reason CHECK ((state = 'active' AND reason_code IS NULL) OR (state <> 'active' AND reason_code IS NOT NULL AND btrim(reason_code) <> '')),
    ADD CONSTRAINT ck_chain_assets_verification CHECK (state <> 'active' OR verified_position IS NOT NULL);

ALTER TABLE public.chain_sweep_policies
    DROP CONSTRAINT chain_sweep_policies_asset_fkey,
    ADD CONSTRAINT chain_sweep_policies_asset_fkey
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets (id, blockchain_id);

CREATE TRIGGER chain_assets_console_notify AFTER INSERT OR UPDATE ON public.chain_assets
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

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
        OR OLD.registered_revision IS DISTINCT FROM NEW.registered_revision
        OR OLD.coin_id IS DISTINCT FROM NEW.coin_id
        OR OLD.created_at IS DISTINCT FROM NEW.created_at THEN
        RAISE EXCEPTION 'chain asset identity is immutable'
            USING ERRCODE = '55000';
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
      FROM chain_assets
     WHERE id = NEW.chain_asset_id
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
           asset.state,
           -- A sweep moves an asset its enabled policy sweeps; a payout or a gas top-up one the treasury pays out.
           CASE WHEN NEW.kind = 'sweep' THEN EXISTS (
                    SELECT 1 FROM chain_sweep_policies AS policy
                     WHERE policy.chain_asset_id = asset.id AND policy.blockchain_id = asset.blockchain_id
                       AND policy.enabled)
                ELSE asset.withdraw_enabled END
      INTO configured_model,
           configured_decimals,
           configured_state,
           configured_withdraw
      FROM chain_assets asset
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

CREATE OR REPLACE VIEW public.chain_asset_deployments AS
SELECT asset.id AS chain_asset_id, asset.coin_id, asset.blockchain_id, asset.standard, asset.decimals, asset.identity,
       asset.state, asset.deposit_enabled, asset.withdraw_enabled,
       EXISTS (SELECT 1 FROM public.chain_sweep_policies AS policy
                WHERE policy.chain_asset_id = asset.id AND policy.blockchain_id = asset.blockchain_id
                  AND policy.enabled) AS sweep_enabled
  FROM public.chain_assets AS asset;

CREATE OR REPLACE VIEW public.deposit_wallet_accepted_assets AS
SELECT requested.deposit_wallet_id, requested.blockchain_id, requested.chain_asset_id, requested.created_at
  FROM public.deposit_wallet_requested_assets AS requested
UNION ALL
SELECT deposit.id, deposit.blockchain_id, asset.id, deposit.created_at
  FROM public.deposit_wallets AS deposit
  JOIN public.chain_assets AS asset ON asset.blockchain_id = deposit.blockchain_id
 WHERE deposit.accepts_all_assets AND asset.state = 'active' AND asset.deposit_enabled
   AND NOT EXISTS (SELECT 1 FROM public.deposit_wallet_requested_assets AS requested
                    WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = asset.id);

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
        'asset_allowlist_revisions', 'chain_assets', 'chain_runtime_identities', 'chain_signer_binding_revisions',
        'chain_signer_bindings', 'chain_sweep_policies', 'chain_sweep_switches', 'confirmation_policies',
        'confirmation_policy_heads', 'evm_fee_policies', 'retired_payout_references', 'treasury_custody', 'wallet_meta',
        'xrpl_supported_issuers'];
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

DROP TABLE public.chain_asset_states;

COMMIT;
