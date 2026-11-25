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

-- An EVM network's payout and sweep fee policy: immutable revisions, the newest one governing from the api's next
-- start. A built-in network's first revision is its compiled default, written at its first start; the console's
-- audited door writes every later one, and Add EVM chain the first of a network it adds. The CHECKs are
-- evmoutbound.NetworkPolicy.Validate.
CREATE TABLE public.evm_fee_policies (
    blockchain_id uuid NOT NULL,
    revision bigint NOT NULL,
    gas_headroom_bps integer NOT NULL,
    base_fee_headroom_bps integer NOT NULL,
    slow_fee_multiplier_bps integer NOT NULL,
    normal_fee_multiplier_bps integer NOT NULL,
    fast_fee_multiplier_bps integer NOT NULL,
    maximum_gas_limit bigint NOT NULL,
    maximum_fee_per_gas_atomic numeric NOT NULL,
    maximum_total_fee_atomic numeric NOT NULL,
    created_by text NOT NULL,
    change_reason text NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT statement_timestamp(),
    CONSTRAINT evm_fee_policies_pkey PRIMARY KEY (blockchain_id, revision),
    CONSTRAINT evm_fee_policies_blockchain_id_fkey FOREIGN KEY (blockchain_id)
        REFERENCES public.blockchains(id) ON DELETE RESTRICT,
    CONSTRAINT ck_evm_fee_policies_revision CHECK (revision > 0),
    CONSTRAINT ck_evm_fee_policies_multipliers CHECK (
        gas_headroom_bps BETWEEN 10000 AND 100000
        AND base_fee_headroom_bps BETWEEN 10000 AND 100000
        AND slow_fee_multiplier_bps BETWEEN 10000 AND 100000
        AND normal_fee_multiplier_bps BETWEEN 10000 AND 100000
        AND fast_fee_multiplier_bps BETWEEN 10000 AND 100000
        AND slow_fee_multiplier_bps <= normal_fee_multiplier_bps
        AND normal_fee_multiplier_bps <= fast_fee_multiplier_bps),
    CONSTRAINT ck_evm_fee_policies_ceilings CHECK (
        maximum_gas_limit > 0
        AND maximum_fee_per_gas_atomic > 0 AND maximum_fee_per_gas_atomic = trunc(maximum_fee_per_gas_atomic)
        AND maximum_fee_per_gas_atomic
            <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric
        AND maximum_total_fee_atomic > 0 AND maximum_total_fee_atomic = trunc(maximum_total_fee_atomic)
        AND maximum_total_fee_atomic
            <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric),
    CONSTRAINT ck_evm_fee_policies_created_by CHECK (btrim(created_by) <> ''),
    CONSTRAINT ck_evm_fee_policies_change_reason CHECK (btrim(change_reason) <> '')
);

ALTER TABLE public.evm_fee_policies OWNER TO fiatless_schema_owner;

CREATE FUNCTION public.reject_evm_fee_policy_mutation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    RAISE EXCEPTION 'EVM fee policies are immutable; write the next revision'
        USING ERRCODE = '55000';
END;
$$;

ALTER FUNCTION public.reject_evm_fee_policy_mutation() OWNER TO fiatless_schema_owner;

CREATE TRIGGER evm_fee_policies_immutable BEFORE DELETE OR UPDATE ON public.evm_fee_policies
    FOR EACH ROW EXECUTE FUNCTION public.reject_evm_fee_policy_mutation();

-- The api writes revisions and never changes one; the console reads them, and its door writes through the api.
GRANT SELECT, INSERT ON public.evm_fee_policies TO fiatless_runtime;
GRANT SELECT ON public.evm_fee_policies TO fiatless_admin;

-- The console seeds only missing roles, so an install's seeded operator takes the fee-limit door's key here. A role an
-- administrator created or saved is theirs, and an empty one is the console's to fill at its start.
-- Sorted as the console stores grants (validateGrants: JavaScript's order, the C collation's).
UPDATE public.admin_roles AS role
   SET permissions = (SELECT jsonb_agg(granted.key ORDER BY granted.key COLLATE "C")
                        FROM jsonb_array_elements_text(role.permissions || '["custom:fee_policy.configure"]'::jsonb)
                             AS granted(key))
 WHERE role.name = 'operator'
   AND jsonb_array_length(role.permissions) > 0
   AND NOT role.permissions @> '["custom:fee_policy.configure"]'::jsonb
   AND NOT EXISTS (
       SELECT 1 FROM public.audit_events AS event
        WHERE event.target_type = 'admin_role' AND event.target_id = role.name
          AND event.action IN ('admin_console.admin_roles.create', 'admin_console.admin_roles.edit'));

COMMIT;
