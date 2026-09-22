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

-- Version 33 -- a sweep policy is a database row, not an environment variable.
--
-- WHAT A SWEEP POLICY IS. "When a deposit wallet holds at least N of this
-- asset, consolidate it to the treasury, leaving R behind." It decides that
-- other people's money moves, so it is operator configuration with money
-- meaning, and it belongs where every other such decision in this system
-- already lives: a row, written through an audited door, fenced by the schema.
--
-- WHY IT IS MOVING. It was four environment variables, one per family, each a
-- JSON list naming assets by key. Two things followed from that and both bit.
--
-- First, an environment variable can name an asset that does not exist. On
-- 2026-09-22 a database was rebuilt and EVM_SWEEP_POLICIES_JSON still named two
-- ERC-20s that had been admitted by hand on the old one. Provisioning refused --
-- correctly, because a policy on an asset that is not sweepable would make the
-- lane report success while consolidating nothing -- and the chain could not
-- compose. The way out was circular: enable-asset records the chain position it
-- verified the asset at, and refuses a chain that has ingested nothing, so the
-- chain had to run before the token could be enabled, and could not run until
-- it was. A row cannot name an asset that does not exist; the foreign key below
-- is the whole argument.
--
-- Second, the invariant lived in Go, at boot. internal/app/chains/custody.go
-- held it in both directions -- every sweep_enabled asset must be named by the
-- environment, and every named asset must be sweep_enabled -- and it could only
-- be checked once, at composition, against a value that was not in the database
-- at all. Below it is two triggers on the rows themselves, so it holds at every
-- write instead of at every start.
--
-- WHAT IS NOT MOVING. Whether THIS PROCESS runs a sweep worker at all
-- (*_SWEEP_ENABLED), how often it ticks (*_SWEEP_POLL_INTERVAL) and the chain's
-- own protocol constants (XRPL_SWEEP_FEE_DROPS and the like) are deployment
-- topology, not money policy. They stay in the environment, where a replica's
-- own configuration belongs.
--
-- DEFAULT OFF, AND THAT IS THE POINT. This table starts empty on every
-- database, including one migrated from a deployment that had policies in its
-- environment. Nothing is swept until an operator says so through the door,
-- naming themselves and their reason. A migration that guessed at thresholds
-- from an environment this schema cannot see would be inventing a decision
-- about other people's money.

CREATE TABLE public.chain_sweep_policies (
    chain_asset_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    -- The threshold and the remainder, as canonical decimals in the asset's own
    -- units -- the same shape the ledger stores, so no scale is imposed here
    -- that an asset's decimals would not admit. internal/evmsweep validates
    -- them against the asset's decimals, which this table cannot see.
    minimum_sweep_amount numeric NOT NULL,
    retain_amount numeric DEFAULT 0 NOT NULL,
    created_by character varying(255) NOT NULL,
    change_reason text NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT chain_sweep_policies_pkey PRIMARY KEY (chain_asset_id),
    -- The pair, not the asset alone: chain_asset_states is unique on
    -- (chain_asset_id, blockchain_id), and carrying the network here lets the
    -- lane read a network's whole policy set without a join.
    CONSTRAINT chain_sweep_policies_asset_fkey
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_asset_states (chain_asset_id, blockchain_id),
    -- Exactly the rules internal/evmsweep's AssetPolicy.validate already
    -- applies, and no more. There is deliberately NO rule that retain is below
    -- minimum: Go does not have one, and a schema stricter than the code it
    -- fences refuses configurations that are valid today.
    CONSTRAINT ck_chain_sweep_policies_minimum CHECK (minimum_sweep_amount > 0),
    CONSTRAINT ck_chain_sweep_policies_retain CHECK (retain_amount >= 0),
    CONSTRAINT ck_chain_sweep_policies_created_by CHECK (btrim((created_by)::text) <> ''),
    CONSTRAINT ck_chain_sweep_policies_reason CHECK (btrim(change_reason) <> ''),
    CONSTRAINT chain_sweep_policies_check CHECK (updated_at >= created_at)
);

CREATE INDEX idx_chain_sweep_policies_network
    ON public.chain_sweep_policies (blockchain_id, chain_asset_id);

ALTER TABLE public.chain_sweep_policies OWNER TO fiatless_schema_owner;

-- The invariant custody.go used to check at boot, in the direction "a policy
-- must be on a sweepable asset". The foreign key proves the asset exists; this
-- proves it is one the lane would actually plan.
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
            'grant it with enable-asset -sweep in the same transaction'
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

-- And the other direction, which is the one a boot-time check could never hold:
-- the capability cannot be quietly withdrawn from an asset a policy still
-- names. But it has to distinguish two writes that look identical in this
-- column, because one of them is an emergency.
--
--   * The asset STAYS listed and an operator takes the sweep capability away.
--     That is a policy decision and the policy must go with it, in the same
--     transaction, through the same door. Refused otherwise.
--
--   * The asset is QUARANTINED or REJECTED. ck_chain_asset_states_capabilities
--     forces every capability off when the state leaves 'active', so quarantine
--     arrives here looking exactly like the case above. Refusing it would put
--     this fence in front of the one action an operator takes when an asset
--     turns out to be dangerous. So the policy is deleted with it: a
--     quarantined asset cannot be swept, and re-listing it starts from no
--     policy rather than silently resuming a threshold nobody re-approved.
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

-- The runtime READS the policy set at composition and never writes it.
--
-- fiatless_admin gets NOTHING here, deliberately. The console's grants and the
-- console's resources are checked against each other
-- (TestDatabaseRoleBoundaryMatchesAdminForthResources), so a privilege issued
-- before the door that uses it is a role holding an authority nothing can
-- exercise and nobody is reviewing. The write grant arrives in the same change
-- as the audited door and the resource that declares it.
GRANT SELECT ON public.chain_sweep_policies TO fiatless_runtime;

COMMIT;
