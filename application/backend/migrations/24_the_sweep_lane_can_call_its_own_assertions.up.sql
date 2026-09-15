BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 24 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 24 — the sweep lane may call the two helpers its own triggers invoke.
--
-- The layer under version 23, found the same way: on a freshly purged database
-- with the lane switched on, opening a session answered
--
--     500 "could not run the sweep session tick"
--     task=canonical-tron-sweep-session
--       err="permission denied for function
--            assert_evm_sweep_reservation_consistency (SQLSTATE 42501)"
--
-- WHY TABLE GRANTS WERE NOT ENOUGH. PostgreSQL does not check EXECUTE when a
-- TRIGGER fires its function, so version 23's table privileges were sufficient
-- to reach the triggers. But a function that another function CALLS is checked
-- against the current user, and two trigger bodies call a helper:
--
--   check_evm_sweep_reservation_consistency -> assert_evm_sweep_reservation_consistency
--   validate_new_evm_sweep_fee_reservation  -> acquire_evm_address_lane_lock
--
-- Both helpers carry EXECUTE for fiatless_sweep_writer and nobody else. That
-- ACL is the schema's own statement of which functions the sweep lane must be
-- able to call directly -- the author marked exactly these two -- and it is
-- mirrored here to the role the lane actually runs as, for the reason version
-- 23 gives: fiatless_sweep_writer is NOLOGIN, its membership is revoked at
-- bootstrap, and no production code calls SET ROLE.
--
-- SO THIS IS TWO FUNCTIONS, not the seventy-five others the runtime cannot
-- execute. Those are trigger bodies, reached only by the trigger mechanism,
-- which needs no EXECUTE; granting them would widen the surface for nothing.
-- The proof block below asserts exactly that: these two gained EXECUTE and a
-- trigger body that was withheld stayed withheld.
GRANT EXECUTE ON FUNCTION
    public.assert_evm_sweep_reservation_consistency(checked_session_id uuid)
    TO fiatless_runtime;

GRANT EXECUTE ON FUNCTION
    public.acquire_evm_address_lane_lock(checked_blockchain_id uuid, checked_address text)
    TO fiatless_runtime;

DO $proof$
BEGIN
    IF NOT has_function_privilege('fiatless_runtime',
        'public.assert_evm_sweep_reservation_consistency(uuid)', 'EXECUTE')
       OR NOT has_function_privilege('fiatless_runtime',
        'public.acquire_evm_address_lane_lock(uuid, text)', 'EXECUTE') THEN
        RAISE EXCEPTION 'migration 24 did not grant the sweep lane its helpers'
            USING ERRCODE = '42501';
    END IF;
    -- A trigger body stays withheld: this migration must not have widened into
    -- the functions the trigger mechanism reaches on its own.
    IF has_function_privilege('fiatless_runtime',
        'public.protect_evm_sweep_fee_reservation()', 'EXECUTE') THEN
        RAISE EXCEPTION 'migration 24 widened past the two helpers'
            USING ERRCODE = '42501';
    END IF;
END;
$proof$;

COMMIT;
