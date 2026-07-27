BEGIN;

DROP TRIGGER IF EXISTS chain_assets_identity_immutable ON chain_assets;
DROP TRIGGER IF EXISTS blockchains_codec_identity_immutable ON blockchains;
DROP TRIGGER IF EXISTS chains_codec_identity_immutable ON chains;

DROP TABLE IF EXISTS chain_effects;
DROP TABLE IF EXISTS chain_events;
DROP TABLE IF EXISTS chain_sync_checkpoints;
DROP TABLE IF EXISTS chain_blocks;
DROP TABLE IF EXISTS chain_assets;
DROP INDEX IF EXISTS uq_tokens_id_blockchain;

DROP TRIGGER IF EXISTS asset_allowlist_revisions_immutable ON asset_allowlist_revisions;
DROP TABLE IF EXISTS asset_allowlist_revisions;
DROP FUNCTION IF EXISTS reject_asset_allowlist_revision_mutation();
DROP FUNCTION IF EXISTS reject_chain_asset_identity_mutation();
DROP FUNCTION IF EXISTS reject_blockchain_codec_identity_mutation();
DROP FUNCTION IF EXISTS reject_chain_codec_identity_mutation();

COMMIT;
