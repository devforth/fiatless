BEGIN;

-- A database UUID is an internal resource identity; namespace + reference is
-- the protocol identity that a node reports. This immutable one-to-one bridge
-- prevents a dynamic configuration entry from attaching one UUID to a
-- different chain ID after startup. Operators must insert every binding
-- explicitly through an audited deployment step; this migration seeds none.
CREATE TABLE chain_runtime_identities (
    blockchain_id UUID PRIMARY KEY
        REFERENCES blockchains(id) ON DELETE RESTRICT,
    namespace VARCHAR(8) NOT NULL,
    reference VARCHAR(32) NOT NULL,
    activated_at TIMESTAMPTZ(6) NOT NULL,
    created_by VARCHAR(255) NOT NULL,
    change_reason TEXT NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_chain_runtime_identities_protocol
        UNIQUE (namespace, reference),
    CONSTRAINT ck_chain_runtime_identities_namespace CHECK (
        namespace ~ '^[-a-z0-9]{3,8}$'
    ),
    CONSTRAINT ck_chain_runtime_identities_reference CHECK (
        reference ~ '^[-_a-zA-Z0-9]{1,32}$'
    ),
    CONSTRAINT ck_chain_runtime_identities_audit CHECK (
        btrim(created_by) <> '' AND
        btrim(change_reason) <> '' AND
        activated_at >= created_at
    )
);

COMMENT ON TABLE chain_runtime_identities IS
    'Immutable audited binding from an internal blockchain UUID to one CAIP-2 namespace/reference protocol identity.';
COMMENT ON COLUMN chain_runtime_identities.namespace IS
    'CAIP-2 namespace, for example eip155. Protocol-specific loaders apply stricter reference rules.';
COMMENT ON COLUMN chain_runtime_identities.reference IS
    'CAIP-2 reference. EVM runtime composition requires a canonical positive int64 decimal eip155 reference.';

CREATE FUNCTION reject_chain_runtime_identity_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'chain runtime identities are immutable; insert an explicit binding before activation'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER chain_runtime_identities_immutable
BEFORE UPDATE OR DELETE ON chain_runtime_identities
FOR EACH ROW EXECUTE FUNCTION reject_chain_runtime_identity_mutation();

COMMIT;
