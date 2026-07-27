BEGIN;

DROP TRIGGER IF EXISTS chain_signer_bindings_immutable ON chain_signer_bindings;
DROP FUNCTION IF EXISTS reject_chain_signer_binding_mutation();
DROP TABLE IF EXISTS chain_signer_bindings;

COMMIT;
