-- The docs install after its production seeders ran: the treasury holds 0.5 signet BTC,
-- credited the way an operator adjustment credits it.
-- Its scanner has read signet to the node's head, as a running install's has: payouts may draw on the balance.
INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, metadata, created_at,
                          updated_at)
VALUES ('2a7d4c1e-9b3f-4e6a-8d2c-5f1b0e9a7c3d', '3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3', 0,
        '0x' || repeat('1', 64), '0x' || repeat('0', 64), now(), 'canonical', '{}', now(), now());

INSERT INTO chain_sync_checkpoints (
    id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision, version,
    observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at, scanner_stale, scanner_lag,
    created_at, updated_at
)
SELECT '6e1f3b8a-4c2d-4a9e-b7f0-3d5c8e2a1b9f', block.blockchain_id, 'live:bitcoin:canonical:v1', 1, block.id,
       block.block_hash,
       (SELECT max(revision) FROM asset_allowlist_revisions WHERE blockchain_id = block.blockchain_id), 1,
       0, block.block_hash, now(), now(), false, 0, now(), now()
  FROM chain_blocks AS block
 WHERE block.id = '2a7d4c1e-9b3f-4e6a-8d2c-5f1b0e9a7c3d';

INSERT INTO project_asset_accounts (id, blockchain_id, chain_asset_id, status)
SELECT '5f0c2d4e-8b1a-4c3d-9e7f-2a6b8c0d1e3f', blockchain_id, id, 'active'
  FROM chain_assets
 WHERE blockchain_id = '3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3' AND asset_key = 'native';

INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
VALUES ('7c9e1f2a-3b4d-4e5f-8a6b-9c0d1e2f3a4b', 'admin_user', 'operator@shop.example',
        'outbound.balance.adjustment', 'project_asset_account',
        '5f0c2d4e-8b1a-4c3d-9e7f-2a6b8c0d1e3f', now());

INSERT INTO project_asset_postings (
    id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount,
    role, source_type, audit_event_id, created_by, effective_at
)
SELECT '1d2e3f4a-5b6c-4d7e-8f9a-0b1c2d3e4f5a', id, blockchain_id, chain_asset_id, 'credit', 0.5,
       'adjustment', 'operator_adjustment', '7c9e1f2a-3b4d-4e5f-8a6b-9c0d1e2f3a4b',
       'operator@shop.example', now()
  FROM project_asset_accounts
 WHERE id = '5f0c2d4e-8b1a-4c3d-9e7f-2a6b8c0d1e3f';
