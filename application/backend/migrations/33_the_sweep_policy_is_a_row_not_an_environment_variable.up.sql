BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 33 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 33 -- sweep policies move from environment variables into a table
-- written through the operator console. Empty by default: nothing is swept
-- until an operator enters a policy. *_SWEEP_ENABLED and polling stay in env.

CREATE TABLE public.chain_sweep_policies (
    chain_asset_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    -- Canonical decimals in the asset's own units; evmsweep checks the decimals.
    minimum_sweep_amount numeric NOT NULL,
    retain_amount numeric DEFAULT 0 NOT NULL,
    created_by character varying(255) NOT NULL,
    change_reason text NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT chain_sweep_policies_pkey PRIMARY KEY (chain_asset_id),
    -- The pair, so the lane reads a network's policies without a join.
    CONSTRAINT chain_sweep_policies_asset_fkey
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_asset_states (chain_asset_id, blockchain_id),
    -- Exactly AssetPolicy.validate's rules; it has no retain-below-minimum rule.
    CONSTRAINT ck_chain_sweep_policies_minimum CHECK (minimum_sweep_amount > 0),
    CONSTRAINT ck_chain_sweep_policies_retain CHECK (retain_amount >= 0),
    CONSTRAINT ck_chain_sweep_policies_created_by CHECK (btrim((created_by)::text) <> ''),
    CONSTRAINT ck_chain_sweep_policies_reason CHECK (btrim(change_reason) <> ''),
    CONSTRAINT chain_sweep_policies_check CHECK (updated_at >= created_at)
);

CREATE INDEX idx_chain_sweep_policies_network
    ON public.chain_sweep_policies (blockchain_id, chain_asset_id);

ALTER TABLE public.chain_sweep_policies OWNER TO fiatless_schema_owner;

-- Capabilities granted by the old environment variables have no policy row
-- and would stop their chains at the next start. This stops new planning only;
-- in-flight sweeps complete. Bitcoin restores its own flag at startup.
UPDATE public.chain_asset_states
   SET sweep_enabled = false, updated_at = clock_timestamp()
 WHERE sweep_enabled;

-- A policy requires an active asset with the sweep capability.
CREATE FUNCTION public.validate_chain_sweep_policy() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    asset_state VARCHAR(32);
    asset_sweepable BOOLEAN;
BEGIN
    SELECT state, sweep_enabled
      INTO asset_state, asset_sweepable
      FROM chain_asset_states
     WHERE chain_asset_id = NEW.chain_asset_id
       AND blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION
            'sweep policy names an asset that is not on this network'
            USING ERRCODE = '23503';
    END IF;
    IF asset_state <> 'active' THEN
        RAISE EXCEPTION
            'sweep policy requires an active asset, not one that is %', asset_state
            USING ERRCODE = '23514';
    END IF;
    IF NOT asset_sweepable THEN
        RAISE EXCEPTION
            'sweep policy requires the asset to carry the sweep capability; '
            'grant it in the same transaction'
            USING ERRCODE = '23514';
    END IF;
    NEW.updated_at := clock_timestamp();
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.validate_chain_sweep_policy() OWNER TO fiatless_schema_owner;

CREATE TRIGGER chain_sweep_policies_validate
    BEFORE INSERT OR UPDATE ON public.chain_sweep_policies
    FOR EACH ROW EXECUTE FUNCTION public.validate_chain_sweep_policy();

-- The capability cannot be withdrawn while a policy names the asset, except by
-- quarantine, which forces it off and so takes the policy with it.
CREATE FUNCTION public.protect_sweep_capability_with_policy() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NOT (OLD.sweep_enabled AND NOT NEW.sweep_enabled) THEN
        RETURN NEW;
    END IF;

    IF NEW.state <> 'active' THEN
        DELETE FROM chain_sweep_policies
         WHERE chain_asset_id = OLD.chain_asset_id
           AND blockchain_id = OLD.blockchain_id;
        RETURN NEW;
    END IF;

    IF EXISTS (
        SELECT 1 FROM chain_sweep_policies
         WHERE chain_asset_id = OLD.chain_asset_id
           AND blockchain_id = OLD.blockchain_id) THEN
        RAISE EXCEPTION
            'the sweep capability cannot be withdrawn while a sweep policy '
            'still names this asset; delete the policy in the same transaction'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.protect_sweep_capability_with_policy() OWNER TO fiatless_schema_owner;

CREATE TRIGGER chain_asset_states_sweep_policy_guard
    BEFORE UPDATE OF sweep_enabled, state ON public.chain_asset_states
    FOR EACH ROW EXECUTE FUNCTION public.protect_sweep_capability_with_policy();

-- The console door writes through the backend, like every operator door.
GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_sweep_policies TO fiatless_runtime;

COMMIT;
