BEGIN;

DROP INDEX IF EXISTS idx_chain_events_chain_transaction;
ALTER TABLE chain_events
    DROP CONSTRAINT IF EXISTS fk_chain_events_chain_transaction;
ALTER TABLE chain_events
    DROP COLUMN IF EXISTS chain_transaction_id;

DROP TRIGGER IF EXISTS chain_blocks_confirmation_links_guard ON chain_blocks;
DROP FUNCTION IF EXISTS validate_chain_block_confirmation_links();

DROP TRIGGER IF EXISTS chain_transactions_snapshot_guard ON chain_transactions;
DROP TABLE IF EXISTS chain_transactions;
DROP FUNCTION IF EXISTS validate_chain_transaction_snapshot();

DROP TABLE IF EXISTS confirmation_policy_heads;

DROP TRIGGER IF EXISTS confirmation_policies_immutable ON confirmation_policies;
DROP TABLE IF EXISTS confirmation_policies;
DROP FUNCTION IF EXISTS reject_confirmation_policy_mutation();

COMMIT;
