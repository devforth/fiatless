BEGIN;

-- Immutable custody namespace binding. A blockchain UUID must never silently
-- switch signer profile, SLIP-44 coin type, or derived index-0 address after
-- deposit wallets have been issued.
CREATE TABLE chain_signer_bindings (
    blockchain_id UUID PRIMARY KEY
        REFERENCES blockchains(id) ON DELETE RESTRICT,
    signer_profile VARCHAR(100) NOT NULL,
    derivation_scheme VARCHAR(32) NOT NULL,
    coin_type BIGINT NOT NULL,
    main_address VARCHAR(255) NOT NULL,
    main_derivation_path VARCHAR(255) NOT NULL,
    activated_at TIMESTAMPTZ(6) NOT NULL,
    created_by VARCHAR(255) NOT NULL,
    change_reason TEXT NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT ck_chain_signer_bindings_profile CHECK (
        signer_profile ~ '^[a-z][a-z0-9._-]{0,99}$'
    ),
    CONSTRAINT ck_chain_signer_bindings_scheme CHECK (
        derivation_scheme ~ '^[a-z][a-z0-9._-]{0,31}$'
    ),
    CONSTRAINT ck_chain_signer_bindings_coin_type CHECK (
        coin_type >= 0 AND coin_type < 2147483648
    ),
    CONSTRAINT ck_chain_signer_bindings_values CHECK (
        btrim(main_address) <> '' AND
        btrim(main_derivation_path) <> '' AND
        btrim(created_by) <> '' AND
        btrim(change_reason) <> '' AND
        activated_at >= created_at
    )
);

COMMENT ON TABLE chain_signer_bindings IS
    'Immutable audited binding from a blockchain UUID to its custody derivation namespace and derived index-0 identity.';

CREATE FUNCTION reject_chain_signer_binding_mutation()
RETURNS trigger
LANGUAGE plpgsql
AS $$
BEGIN
    RAISE EXCEPTION 'chain signer bindings are immutable; provision a reviewed binding before activation'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER chain_signer_bindings_immutable
BEFORE UPDATE OR DELETE ON chain_signer_bindings
FOR EACH ROW EXECUTE FUNCTION reject_chain_signer_binding_mutation();

COMMIT;
