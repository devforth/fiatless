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

-- A network sweeps on its own until a person turns its auto sweep off; no row reads as on. Off keeps every policy.
CREATE TABLE public.chain_sweep_switches (
    blockchain_id uuid NOT NULL,
    enabled boolean NOT NULL,
    changed_by character varying(255) NOT NULL,
    change_reason text NOT NULL,
    created_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    updated_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    CONSTRAINT chain_sweep_switches_pkey PRIMARY KEY (blockchain_id),
    CONSTRAINT chain_sweep_switches_blockchain_fkey
        FOREIGN KEY (blockchain_id) REFERENCES public.blockchains (id),
    CONSTRAINT ck_chain_sweep_switches_changed_by CHECK (btrim((changed_by)::text) <> ''),
    CONSTRAINT ck_chain_sweep_switches_reason CHECK (btrim(change_reason) <> ''),
    CONSTRAINT ck_chain_sweep_switches_times CHECK (updated_at >= created_at)
);

ALTER TABLE public.chain_sweep_switches OWNER TO fiatless_schema_owner;

-- A person stopped this asset's sweeping: the default a network writes for an asset with no policy skips it.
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

-- A removal made before this version, still the asset's newest policy change, is a person's decision too.
INSERT INTO public.chain_sweep_declines (chain_asset_id, blockchain_id, declined_by, decline_reason, declined_at)
SELECT newest.chain_asset_id, newest.blockchain_id, newest.actor_id, newest.reason, newest.occurred_at
  FROM (
      SELECT DISTINCT ON (state.chain_asset_id)
             state.chain_asset_id, state.blockchain_id, event.action, event.actor_id, event.occurred_at,
             COALESCE(NULLIF(btrim(event.metadata->>'reason'), ''), 'removed before auto sweep') AS reason
        FROM public.audit_events AS event
        JOIN public.chain_asset_states AS state ON state.chain_asset_id::text = event.target_id
       WHERE event.target_type = 'chain_asset'
         AND event.action IN ('chain_asset.sweep_policy', 'chain_asset.sweep_policy_removed')
       ORDER BY state.chain_asset_id, event.occurred_at DESC, event.created_at DESC, event.id
  ) AS newest
 WHERE newest.action = 'chain_asset.sweep_policy_removed'
   AND NOT EXISTS (SELECT 1 FROM public.chain_sweep_policies AS policy WHERE policy.chain_asset_id = newest.chain_asset_id);

CREATE TRIGGER chain_sweep_switches_console_notify
    AFTER INSERT OR UPDATE ON public.chain_sweep_switches
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

-- The backend's doors write both; the console reads the switch.
GRANT SELECT, INSERT, UPDATE ON public.chain_sweep_switches TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON public.chain_sweep_declines TO fiatless_runtime;
GRANT SELECT ON public.chain_sweep_switches TO fiatless_admin;

COMMIT;
