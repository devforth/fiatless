BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 23 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 23 — the chain-neutral sweep lane is granted the privileges it needs
-- to run at all.
--
-- FOUND BY RUNNING IT, not by reading. With TRON_SWEEP_ENABLED=true and a
-- policy configured, the composed lane failed every ten seconds:
--
--     task=canonical-tron-sweep-planning
--       err="permission denied for table evm_sweep_sessions (SQLSTATE 42501)"
--     task=canonical-tron-sweep-reserve
--       err="permission denied for table evm_sweep_fee_reservations (SQLSTATE 42501)"
--
-- while /readyz reported `money_lanes ok, enabled: Tron` throughout. The lane
-- had never worked on any deployment.
--
-- WHY THE GRANTS WERE NEVER THERE. The tables carry SELECT for
-- fiatless_sweep_writer and almost nothing else: that role holds INSERT on
-- exactly one of the seventeen evm_sweep_* tables and UPDATE on none.
-- docs/adr/0007-durable-evm-sweeping.md:480 explains the intent -- "transaction
-- must execute and verify SET ROLE fiatless_sweep_writer" -- but that design
-- was never built:
--
--   * no production code calls SET ROLE (it appears only in internal/testutil),
--   * pg_has_role('fiatless_runtime','fiatless_sweep_writer','MEMBER') is false,
--     because application/deploy/bootstrap-db-roles.sh REVOKEs every membership
--     between the four fiatless roles,
--   * fiatless_sweep_writer is NOLOGIN, so nothing can connect as it either,
--   * and it lacks the writes anyway, so even the intended design would have
--     failed on the statement after the first INSERT.
--
-- The Bitcoin sweep lane, built earlier and separately, DID get its grants
-- (bitcoin_sweep_* carry SELECT and INSERT for fiatless_runtime). The
-- chain-neutral lane that replaced the per-chain copies never did.
--
-- THE PRIVILEGE SEPARATION IS NOT REBUILT, deliberately. fiatless_runtime
-- already holds full DML on withdrawals, the ledger and chain_effects -- it can
-- already move money and rewrite balances -- so a boundary that fences only the
-- sweep lane's own bookkeeping guards a door in a wall that is not there. What
-- it does buy is a SET ROLE in every sweep transaction whose omission is
-- exactly the outage above. ADR 0007 is amended in the same commit rather than
-- left to read as though this were implemented.
--
-- DELETE IS WITHHELD, and that is the separation worth keeping: every table
-- below is evidence of what the lane did with money. The lane appends and
-- advances state; it never erases. The proof block asserts DELETE did not come
-- along.

-- The seventeen chain-neutral tables plus the four per-family ones the
-- Tron, Solana and XRPL lanes write through.

GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_balance_observations TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_broadcast_attempts TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_canonical_reorg_account_fences TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_canonical_reorg_cases TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_erc20_balance_observations TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_erc20_plan_legs TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_erc20_plans TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_fee_reservations TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_fee_settlements TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_items TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_leg_executions TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_native_plans TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_nonce_allocations TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_reconciliation_cases TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_sessions TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_signed_transaction_intents TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.evm_sweep_transaction_links TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.solana_sweep_transaction_intents TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.tron_sweep_transaction_intents TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.xrpl_sweep_account_reserves TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON TABLE public.xrpl_sweep_transaction_intents TO fiatless_runtime;

DO $proof$
DECLARE
    expected TEXT[] := ARRAY[
        'evm_sweep_balance_observations',
        'evm_sweep_broadcast_attempts',
        'evm_sweep_canonical_reorg_account_fences',
        'evm_sweep_canonical_reorg_cases',
        'evm_sweep_erc20_balance_observations',
        'evm_sweep_erc20_plan_legs',
        'evm_sweep_erc20_plans',
        'evm_sweep_fee_reservations',
        'evm_sweep_fee_settlements',
        'evm_sweep_items',
        'evm_sweep_leg_executions',
        'evm_sweep_native_plans',
        'evm_sweep_nonce_allocations',
        'evm_sweep_reconciliation_cases',
        'evm_sweep_sessions',
        'evm_sweep_signed_transaction_intents',
        'evm_sweep_transaction_links',
        'solana_sweep_transaction_intents',
        'tron_sweep_transaction_intents',
        'xrpl_sweep_account_reserves',
        'xrpl_sweep_transaction_intents'
    ];
    name TEXT;
    missing TEXT := NULL;
    overreach TEXT := NULL;
BEGIN
    FOREACH name IN ARRAY expected LOOP
        IF NOT (has_table_privilege('fiatless_runtime', 'public.'||name, 'SELECT')
            AND has_table_privilege('fiatless_runtime', 'public.'||name, 'INSERT')
            AND has_table_privilege('fiatless_runtime', 'public.'||name, 'UPDATE')) THEN
            missing := coalesce(missing||', ', '') || name;
        END IF;
        IF has_table_privilege('fiatless_runtime', 'public.'||name, 'DELETE') THEN
            overreach := coalesce(overreach||', ', '') || name;
        END IF;
    END LOOP;
    IF missing IS NOT NULL THEN
        RAISE EXCEPTION 'migration 23 left the sweep lane without privileges on %', missing
            USING ERRCODE = '42501';
    END IF;
    IF overreach IS NOT NULL THEN
        RAISE EXCEPTION 'migration 23 granted DELETE on evidence tables: %', overreach
            USING ERRCODE = '42501';
    END IF;
END;
$proof$;

COMMIT;
