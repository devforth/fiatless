BEGIN;
SET LOCAL search_path = pg_catalog, public;

-- Security-sticky down migration. Runtime/admin/PUBLIC/default hardening stays
-- in force; rolling back migration 24 only removes the sweep writer's
-- grants and its lock-ticket guards.

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 24 down must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Remove guards before their function; DROP TRIGGER takes the required table
-- lock and the transaction keeps grant removal atomic to other sessions.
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
    END LOOP;
END;
$$;

DROP FUNCTION IF EXISTS public.reject_fiatless_sweep_writer_lock_ticket_update();

REVOKE SELECT ON TABLE
    projects,
    blockchains,
    chains,
    chain_assets,
    chain_asset_states,
    asset_allowlist_revisions,
    chain_runtime_identities,
    chain_signer_bindings,
    chain_sync_checkpoints,
    deposit_wallets,
    deposit_wallet_requested_assets,
    wallets,
    wallet_meta,
    confirmation_policy_heads,
    confirmation_policies,
    chain_blocks,
    chain_effects,
    chain_events,
    chain_transactions,
    evm_sweep_sessions,
    evm_sweep_items,
    evm_sweep_balance_observations,
    evm_sweep_native_plans,
    evm_sweep_erc20_balance_observations,
    evm_sweep_erc20_plans,
    evm_sweep_erc20_plan_legs
FROM fiatless_sweep_writer;

REVOKE INSERT ON TABLE evm_sweep_sessions FROM fiatless_sweep_writer;
REVOKE UPDATE (
    status,
    lease_owner,
    lease_acquired_at,
    lease_expires_at,
    lease_fencing_token,
    attempt_count,
    last_attempt_at,
    failure_code,
    planning_cursor,
    updated_at
) ON evm_sweep_sessions FROM fiatless_sweep_writer;

REVOKE INSERT (
    id, session_id, project_id, blockchain_id, chain_asset_id,
    deposit_wallet_id, source_address, derivation_path, status,
    skip_reason_code, created_at, updated_at
) ON evm_sweep_items FROM fiatless_sweep_writer;
REVOKE UPDATE (status, skip_reason_code, updated_at)
    ON evm_sweep_items FROM fiatless_sweep_writer;

REVOKE INSERT (
    id, evm_sweep_item_id, blockchain_id, checkpoint_id, checkpoint_version,
    confirmation_policy_id, confirmation_policy_version, block_id, block_position,
    block_hash, source_address, eip155_chain_id, provider,
    confirmed_effects_balance_atomic, node_balance_atomic, observed_at
) ON evm_sweep_balance_observations FROM fiatless_sweep_writer;
REVOKE INSERT (
    id, evm_sweep_item_id, balance_observation_id, blockchain_id, chain_asset_id,
    plan_generation, outcome, source_address, destination_address, eip155_chain_id,
    sweep_policy_digest, balance_ceiling_atomic, minimum_sweep_amount_atomic,
    retain_amount_atomic, fee_policy, fee_mode, fee_provider, fee_policy_digest,
    fee_observed_block_position, fee_observed_block_hash,
    fee_observed_base_fee_atomic, gas_limit, legacy_gas_price_atomic,
    max_priority_fee_atomic, max_fee_per_gas_atomic, maximum_fee_atomic,
    amount_atomic, fee_quote_started_at, planned_at
) ON evm_sweep_native_plans FROM fiatless_sweep_writer;
REVOKE INSERT (
    id, evm_sweep_item_id, blockchain_id, token_chain_asset_id,
    native_chain_asset_id, checkpoint_id, checkpoint_version,
    confirmation_policy_id, confirmation_policy_version, block_id, block_position,
    block_hash, source_address, token_contract_address, eip155_chain_id, provider,
    confirmed_effects_token_balance_atomic, node_token_balance_atomic,
    confirmed_effects_native_balance_atomic, node_native_balance_atomic, observed_at
) ON evm_sweep_erc20_balance_observations FROM fiatless_sweep_writer;
REVOKE INSERT (
    id, evm_sweep_item_id, erc20_balance_observation_id, blockchain_id,
    plan_generation, token_chain_asset_id, native_chain_asset_id,
    token_contract_address, source_address, treasury_address, eip155_chain_id,
    sweep_policy_digest, token_balance_ceiling_atomic, native_balance_ceiling_atomic,
    minimum_sweep_amount_atomic, retain_amount_atomic, token_amount_atomic,
    fee_policy, fee_policy_digest, outcome, aggregate_maximum_fee_atomic,
    fee_quote_started_at, planned_at
) ON evm_sweep_erc20_plans FROM fiatless_sweep_writer;
REVOKE INSERT (
    id, erc20_plan_id, blockchain_id, ordinal, kind, depends_on_leg_id,
    from_address, to_address, value_atomic, calldata, calldata_digest,
    fee_observed_block_position, fee_observed_block_hash,
    fee_observed_base_fee_atomic, fee_provider, fee_mode, gas_limit,
    legacy_gas_price_atomic, max_priority_fee_atomic, max_fee_per_gas_atomic,
    maximum_fee_atomic
) ON evm_sweep_erc20_plan_legs FROM fiatless_sweep_writer;

REVOKE UPDATE (id) ON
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
FROM fiatless_sweep_writer;
REVOKE UPDATE (chain_asset_id) ON chain_asset_states
    FROM fiatless_sweep_writer;
REVOKE UPDATE (blockchain_id) ON
    chain_runtime_identities,
    chain_signer_bindings,
    confirmation_policy_heads
FROM fiatless_sweep_writer;
REVOKE UPDATE (deposit_wallet_id) ON deposit_wallet_requested_assets
    FROM fiatless_sweep_writer;

REVOKE USAGE ON SCHEMA public FROM fiatless_sweep_writer;
DO $$
BEGIN
    EXECUTE format(
        'REVOKE CONNECT ON DATABASE %I FROM fiatless_sweep_writer',
        current_database()
    );
END;
$$;

COMMIT;
