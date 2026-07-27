BEGIN;
SET LOCAL search_path = pg_catalog, public;

-- Migration 24 — fixed database identities and least-privilege application ACLs.
--
-- Roles and ownership are deployment concerns. This migration deliberately
-- creates no roles and transfers no objects: it refuses to change ACLs until
-- the deployment has provisioned the exact identities and ownership boundary.

DO $$
DECLARE
    required_role TEXT;
    role_row RECORD;
    owner_oid OID;
    bad_membership TEXT;
    bad_object TEXT;
    application_roles CONSTANT TEXT[] := ARRAY[
        'fiatless_schema_owner',
        'fiatless_runtime',
        'fiatless_admin',
        'fiatless_sweep_writer'
    ];
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 24 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;

    FOREACH required_role IN ARRAY application_roles LOOP
        SELECT oid, rolname, rolcanlogin, rolinherit, rolsuper, rolcreatedb, rolcreaterole,
               rolreplication, rolbypassrls
          INTO role_row
          FROM pg_roles
         WHERE rolname = required_role;

        IF NOT FOUND THEN
            RAISE EXCEPTION 'required database role % is not provisioned', required_role
                USING ERRCODE = '42704';
        END IF;
        IF role_row.rolinherit OR role_row.rolsuper OR
           role_row.rolcreatedb OR role_row.rolcreaterole OR
           role_row.rolreplication OR role_row.rolbypassrls THEN
            RAISE EXCEPTION 'database role % has forbidden elevated attributes', required_role
                USING ERRCODE = '42501';
        END IF;
        IF required_role = 'fiatless_sweep_writer' AND role_row.rolcanlogin THEN
            RAISE EXCEPTION 'fiatless_sweep_writer must be NOLOGIN'
                USING ERRCODE = '42501';
        ELSIF required_role <> 'fiatless_sweep_writer' AND NOT role_row.rolcanlogin THEN
            RAISE EXCEPTION 'database role % must be LOGIN', required_role
                USING ERRCODE = '42501';
        END IF;
    END LOOP;

    SELECT format('%I is a member of %I', member_role.rolname, granted_role.rolname)
      INTO bad_membership
      FROM pg_auth_members AS membership
      JOIN pg_roles AS member_role ON member_role.oid = membership.member
      JOIN pg_roles AS granted_role ON granted_role.oid = membership.roleid
     WHERE member_role.rolname = ANY (application_roles)
        OR granted_role.rolname = ANY (application_roles)
     ORDER BY member_role.rolname, granted_role.rolname
     LIMIT 1;
    IF bad_membership IS NOT NULL THEN
        RAISE EXCEPTION 'application database roles must have no role memberships: %', bad_membership
            USING ERRCODE = '42501';
    END IF;

    SELECT oid INTO owner_oid
      FROM pg_roles
     WHERE rolname = 'fiatless_schema_owner';

    IF NOT EXISTS (
        SELECT 1
          FROM pg_database
         WHERE datname = current_database() AND datdba = owner_oid
    ) THEN
        RAISE EXCEPTION 'current database must be owned by fiatless_schema_owner'
            USING ERRCODE = '55000';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM pg_namespace
         WHERE nspname = 'public' AND nspowner = owner_oid
    ) THEN
        RAISE EXCEPTION 'public schema must be owned by fiatless_schema_owner'
            USING ERRCODE = '55000';
    END IF;

    SELECT format('%I.%I', namespace.nspname, relation.relname)
      INTO bad_object
      FROM pg_class AS relation
      JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
     WHERE namespace.nspname = 'public' AND relation.relowner <> owner_oid
     ORDER BY relation.relname
     LIMIT 1;
    IF bad_object IS NOT NULL THEN
        RAISE EXCEPTION 'public relation % is not owned by fiatless_schema_owner', bad_object
            USING ERRCODE = '55000';
    END IF;

    bad_object := NULL;
    SELECT routine.oid::regprocedure::text
      INTO bad_object
      FROM pg_proc AS routine
      JOIN pg_namespace AS namespace ON namespace.oid = routine.pronamespace
     WHERE namespace.nspname = 'public' AND routine.proowner <> owner_oid
     ORDER BY routine.oid::regprocedure::text
     LIMIT 1;
    IF bad_object IS NOT NULL THEN
        RAISE EXCEPTION 'public routine % is not owned by fiatless_schema_owner', bad_object
            USING ERRCODE = '55000';
    END IF;

    bad_object := NULL;
    SELECT routine.oid::regprocedure::text
      INTO bad_object
      FROM pg_proc AS routine
      JOIN pg_namespace AS namespace ON namespace.oid = routine.pronamespace
     WHERE namespace.nspname = 'public' AND routine.prosecdef
     ORDER BY routine.oid::regprocedure::text
     LIMIT 1;
    IF bad_object IS NOT NULL THEN
        RAISE EXCEPTION 'public routine % is SECURITY DEFINER; review it before granting runtime execution', bad_object
            USING ERRCODE = '55000';
    END IF;

    bad_object := NULL;
    SELECT format('%I.%I', namespace.nspname, type.typname)
      INTO bad_object
      FROM pg_type AS type
      JOIN pg_namespace AS namespace ON namespace.oid = type.typnamespace
     WHERE namespace.nspname = 'public' AND type.typowner <> owner_oid
     ORDER BY type.typname
     LIMIT 1;
    IF bad_object IS NOT NULL THEN
        RAISE EXCEPTION 'public type % is not owned by fiatless_schema_owner', bad_object
            USING ERRCODE = '55000';
    END IF;
END;
$$;

-- Freeze capability and work state through commit. An ACL cutover must not
-- strand or hand off a session that an old owner-credential process can still
-- advance after the new least-privilege boundary commits.
LOCK TABLE chain_asset_states, chain_runtime_identities, evm_sweep_sessions
    IN SHARE ROW EXCLUSIVE MODE;
DO $$
BEGIN
    IF EXISTS (
        SELECT 1
          FROM chain_asset_states AS state
          JOIN chain_runtime_identities AS runtime
            ON runtime.blockchain_id = state.blockchain_id
         WHERE runtime.namespace = 'eip155' AND state.sweep_enabled
    ) THEN
        RAISE EXCEPTION 'EVM sweep capability must be disabled before database role cutover'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1 FROM evm_sweep_sessions WHERE status <> 'failed'
    ) THEN
        RAISE EXCEPTION 'nonterminal EVM sweep sessions must be drained before database role cutover'
            USING ERRCODE = '55000';
    END IF;
END;
$$;

-- Database and schema access. Application identities may connect and resolve
-- reviewed public objects, but cannot create database/schema objects or use a
-- database-owned temporary schema.
DO $$
BEGIN
    EXECUTE format(
        'REVOKE ALL PRIVILEGES ON DATABASE %I FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer',
        current_database()
    );
    EXECUTE format(
        'GRANT CONNECT ON DATABASE %I TO fiatless_runtime, fiatless_admin, fiatless_sweep_writer',
        current_database()
    );
END;
$$;

REVOKE ALL PRIVILEGES ON SCHEMA public
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;
GRANT USAGE ON SCHEMA public
    TO fiatless_runtime, fiatless_admin, fiatless_sweep_writer;

-- Start from a closed boundary for every existing object. New owner-created
-- objects also remain closed until a later reviewed migration grants them.
REVOKE ALL PRIVILEGES ON ALL TABLES IN SCHEMA public
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;
REVOKE ALL PRIVILEGES ON ALL SEQUENCES IN SCHEMA public
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;
REVOKE ALL PRIVILEGES ON ALL FUNCTIONS IN SCHEMA public
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;

ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner
    REVOKE ALL PRIVILEGES ON TABLES
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;
ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner
    REVOKE ALL PRIVILEGES ON SEQUENCES
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;
-- This must be global for the owner. A schema-specific revoke cannot remove
-- PostgreSQL's global default PUBLIC EXECUTE privilege for routines.
ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner
    REVOKE ALL PRIVILEGES ON FUNCTIONS
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;
ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner
    REVOKE ALL PRIVILEGES ON TYPES
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;
ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner
    REVOKE ALL PRIVILEGES ON SCHEMAS
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;

-- Per-schema default ACLs are additive to the global defaults above. Remove
-- any legacy grants stored specifically for public as well, or those grants
-- would silently reopen future owner-created objects after this migration.
ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner IN SCHEMA public
    REVOKE ALL PRIVILEGES ON TABLES
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;
ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner IN SCHEMA public
    REVOKE ALL PRIVILEGES ON SEQUENCES
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;
ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner IN SCHEMA public
    REVOKE ALL PRIVILEGES ON FUNCTIONS
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;
ALTER DEFAULT PRIVILEGES FOR ROLE fiatless_schema_owner IN SCHEMA public
    REVOKE ALL PRIVILEGES ON TYPES
    FROM PUBLIC, fiatless_runtime, fiatless_admin, fiatless_sweep_writer;

-- Main backend runtime. The allowlist is intentionally explicit: a future
-- table receives no application privilege until its owning migration grants it.
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE
    api_keys, asset_activation_jobs, asset_allowlist_revisions, audit_events,
    blockchain_parse_errors, blockchain_parses, blockchains, chain_asset_states,
    chain_assets, chain_blocks, chain_effects, chain_event_observations,
    chain_events, chain_ingest_conflicts, chain_runtime_identities,
    chain_signer_bindings, chain_sync_checkpoints, chain_transactions, chains,
    coins, confirmation_policies, confirmation_policy_heads,
    deposit_wallet_requested_assets, deposit_wallets, evm_account_nonce_states,
    evm_nonce_allocations, history_backfill_job_assets, history_backfill_jobs,
    idempotency_keys, outbound_broadcast_attempts,
    outbound_canonical_reorg_account_fences, outbound_canonical_reorg_cases,
    outbound_canonical_reorg_posting_links, outbound_reconciliation_cases,
    outbox_events, project_asset_accounts, project_asset_postings,
    project_chain_transaction_roles, project_chain_transactions, projects,
    signed_transaction_intents, sweeping_sessions, sweeps, tokens, transactions,
    utxos, wallet_meta, wallet_sync_cursors, wallets, withdrawal_reservations,
    withdrawals
TO fiatless_runtime;

GRANT SELECT ON TABLE
    evm_sweep_sessions, evm_sweep_items, evm_sweep_balance_observations,
    evm_sweep_native_plans, evm_sweep_erc20_balance_observations,
    evm_sweep_erc20_plans,
    evm_sweep_erc20_plan_legs
TO fiatless_runtime;

-- All currently installed routines are migration-reviewed and SECURITY
-- INVOKER. This permits runtime trigger/helper call chains while the hardened
-- global default keeps later routines unavailable until explicitly reviewed.
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO fiatless_runtime;

-- Back-office identity: one CRUD authority table plus an explicit read model.
GRANT SELECT, INSERT, UPDATE, DELETE ON TABLE admin_users TO fiatless_admin;
GRANT SELECT ON TABLE
    blockchains, chain_transactions, chains, coins, confirmation_policy_heads,
    sweeping_sessions, sweeps, tokens, transactions, wallet_meta,
    wallet_sync_cursors, wallets
TO fiatless_admin;

-- Sweep planner reference/evidence read authority.
GRANT SELECT ON TABLE
    projects, blockchains, chains, chain_assets, chain_asset_states,
    asset_allowlist_revisions, chain_runtime_identities, chain_signer_bindings,
    chain_sync_checkpoints, deposit_wallets, deposit_wallet_requested_assets,
    wallets, wallet_meta, confirmation_policy_heads, confirmation_policies,
    chain_blocks, chain_effects, chain_events, chain_transactions,
    evm_sweep_sessions, evm_sweep_items, evm_sweep_balance_observations,
    evm_sweep_native_plans, evm_sweep_erc20_balance_observations,
    evm_sweep_erc20_plans,
    evm_sweep_erc20_plan_legs
TO fiatless_sweep_writer;

-- QueueSession explicitly takes ROW EXCLUSIVE on this table, which requires a
-- table-level write privilege. Updates remain restricted to workflow columns.
GRANT INSERT ON TABLE evm_sweep_sessions TO fiatless_sweep_writer;
GRANT UPDATE (
    status, lease_owner, lease_acquired_at, lease_expires_at,
    lease_fencing_token, attempt_count, last_attempt_at, failure_code,
    planning_cursor, updated_at
) ON evm_sweep_sessions TO fiatless_sweep_writer;

GRANT INSERT (
    id, session_id, project_id, blockchain_id, chain_asset_id,
    deposit_wallet_id, source_address, derivation_path, status,
    skip_reason_code, created_at, updated_at
) ON evm_sweep_items TO fiatless_sweep_writer;
GRANT UPDATE (status, skip_reason_code, updated_at)
    ON evm_sweep_items TO fiatless_sweep_writer;

GRANT INSERT (
    id, evm_sweep_item_id, blockchain_id, checkpoint_id, checkpoint_version,
    confirmation_policy_id, confirmation_policy_version, block_id,
    block_position, block_hash, source_address, eip155_chain_id, provider,
    confirmed_effects_balance_atomic, node_balance_atomic, observed_at
) ON evm_sweep_balance_observations TO fiatless_sweep_writer;

GRANT INSERT (
    id, evm_sweep_item_id, balance_observation_id, blockchain_id, chain_asset_id,
    plan_generation, outcome, source_address, destination_address,
    eip155_chain_id, sweep_policy_digest, balance_ceiling_atomic,
    minimum_sweep_amount_atomic, retain_amount_atomic, fee_policy, fee_mode,
    fee_provider, fee_policy_digest, fee_observed_block_position,
    fee_observed_block_hash, fee_observed_base_fee_atomic, gas_limit,
    legacy_gas_price_atomic, max_priority_fee_atomic, max_fee_per_gas_atomic,
    maximum_fee_atomic, amount_atomic, fee_quote_started_at, planned_at
) ON evm_sweep_native_plans TO fiatless_sweep_writer;

GRANT INSERT (
    id, evm_sweep_item_id, blockchain_id, token_chain_asset_id,
    native_chain_asset_id, checkpoint_id, checkpoint_version,
    confirmation_policy_id, confirmation_policy_version, block_id,
    block_position, block_hash, source_address, token_contract_address,
    eip155_chain_id, provider, confirmed_effects_token_balance_atomic,
    node_token_balance_atomic, confirmed_effects_native_balance_atomic,
    node_native_balance_atomic, observed_at
) ON evm_sweep_erc20_balance_observations TO fiatless_sweep_writer;

GRANT INSERT (
    id, evm_sweep_item_id, erc20_balance_observation_id, blockchain_id,
    plan_generation, token_chain_asset_id, native_chain_asset_id,
    token_contract_address, source_address, treasury_address, eip155_chain_id,
    sweep_policy_digest, token_balance_ceiling_atomic, native_balance_ceiling_atomic,
    minimum_sweep_amount_atomic, retain_amount_atomic, token_amount_atomic,
    fee_policy, fee_policy_digest, outcome, aggregate_maximum_fee_atomic,
    fee_quote_started_at, planned_at
) ON evm_sweep_erc20_plans TO fiatless_sweep_writer;

GRANT INSERT (
    id, erc20_plan_id, blockchain_id, ordinal, kind, depends_on_leg_id,
    from_address, to_address, value_atomic, calldata, calldata_digest,
    fee_observed_block_position, fee_observed_block_hash,
    fee_observed_base_fee_atomic, fee_provider, fee_mode, gas_limit,
    legacy_gas_price_atomic, max_priority_fee_atomic, max_fee_per_gas_atomic,
    maximum_fee_atomic
) ON evm_sweep_erc20_plan_legs TO fiatless_sweep_writer;

-- SELECT ... FOR SHARE/UPDATE requires UPDATE privilege on at least one
-- column of every locked table. Grant one inert lock-ticket column, then make
-- every direct writer UPDATE fail at statement entry (including zero-row
-- updates) while preserving row-lock acquisition by SELECT.
CREATE OR REPLACE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    IF pg_has_role(current_user, 'fiatless_sweep_writer', 'MEMBER') OR
       pg_has_role(session_user, 'fiatless_sweep_writer', 'MEMBER') THEN
        RAISE EXCEPTION 'fiatless_sweep_writer lock-ticket columns cannot be updated'
            USING ERRCODE = '42501';
    END IF;
    RETURN NULL;
END;
$$;

DO $$
DECLARE
    guarded_table TEXT;
    guarded_tables CONSTANT TEXT[] := ARRAY[
        'projects',
        'blockchains',
        'chains',
        'chain_assets',
        'chain_asset_states',
        'chain_runtime_identities',
        'chain_signer_bindings',
        'chain_sync_checkpoints',
        'deposit_wallets',
        'wallets',
        'wallet_meta',
        'deposit_wallet_requested_assets',
        'confirmation_policy_heads',
        'confirmation_policies',
        'chain_blocks',
        'evm_sweep_balance_observations',
        'evm_sweep_native_plans',
        'evm_sweep_erc20_balance_observations',
        'evm_sweep_erc20_plans',
        'evm_sweep_erc20_plan_legs'
    ];
BEGIN
    FOREACH guarded_table IN ARRAY guarded_tables LOOP
        EXECUTE format(
            'DROP TRIGGER IF EXISTS fiatless_sweep_writer_lock_ticket_guard ON public.%I',
            guarded_table
        );
        EXECUTE format(
            'CREATE TRIGGER fiatless_sweep_writer_lock_ticket_guard '
            'BEFORE UPDATE ON public.%I FOR EACH STATEMENT '
            'EXECUTE FUNCTION public.reject_fiatless_sweep_writer_lock_ticket_update()',
            guarded_table
        );
    END LOOP;
END;
$$;

GRANT UPDATE (id) ON
    projects,
    blockchains,
    chains,
    chain_assets,
    chain_sync_checkpoints,
    deposit_wallets,
    wallets,
    wallet_meta,
    confirmation_policies,
    chain_blocks,
    evm_sweep_balance_observations,
    evm_sweep_native_plans,
    evm_sweep_erc20_balance_observations,
    evm_sweep_erc20_plans,
    evm_sweep_erc20_plan_legs
TO fiatless_sweep_writer;
GRANT UPDATE (chain_asset_id) ON chain_asset_states TO fiatless_sweep_writer;
GRANT UPDATE (blockchain_id) ON
    chain_runtime_identities,
    chain_signer_bindings,
    confirmation_policy_heads
TO fiatless_sweep_writer;
GRANT UPDATE (deposit_wallet_id) ON deposit_wallet_requested_assets
    TO fiatless_sweep_writer;

COMMIT;
