BEGIN;

DROP TRIGGER IF EXISTS chain_runtime_identities_immutable ON chain_runtime_identities;
DROP FUNCTION IF EXISTS reject_chain_runtime_identity_mutation();
DROP TABLE IF EXISTS chain_runtime_identities;

COMMIT;
