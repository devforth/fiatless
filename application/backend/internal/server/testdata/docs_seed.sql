-- The docs install after its production seeders ran: the treasury holds 0.5 signet BTC,
-- credited the way an operator adjustment credits it.
INSERT INTO project_asset_accounts (id, blockchain_id, chain_asset_id, status)
SELECT '5f0c2d4e-8b1a-4c3d-9e7f-2a6b8c0d1e3f', blockchain_id, id, 'active'
  FROM chain_assets
 WHERE blockchain_id = '3a6a1d9d-e8ec-4808-a296-d6be30c8fdd3' AND asset_key = 'native';

INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
VALUES ('7c9e1f2a-3b4d-4e5f-8a6b-9c0d1e2f3a4b', 'admin_user', 'operator@shop.example',
        'outbound.balance.adjustment', 'project_asset_account',
        '5f0c2d4e-8b1a-4c3d-9e7f-2a6b8c0d1e3f', now());

INSERT INTO project_asset_postings (
    id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount,
    role, source_type, audit_event_id, created_by, effective_at
)
SELECT '1d2e3f4a-5b6c-4d7e-8f9a-0b1c2d3e4f5a', id, blockchain_id, chain_asset_id, 'credit', 0.5, '0.5',
       'adjustment', 'operator_adjustment', '7c9e1f2a-3b4d-4e5f-8a6b-9c0d1e2f3a4b',
       'operator@shop.example', now()
  FROM project_asset_accounts
 WHERE id = '5f0c2d4e-8b1a-4c3d-9e7f-2a6b8c0d1e3f';
