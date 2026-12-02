BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Own Bitcoin addresses are P2TR or P2WPKH (owner, 11-22): no install derives a BIP49 treasury any more, so its arm
-- leaves the branch and a P2SH treasury reads family_off, as an unbound one does. The text is version 155's rollback.
CREATE OR REPLACE VIEW public.treasury_funding_networks AS
 SELECT meta.blockchain_id,
    meta.id AS meta_id,
        CASE
            WHEN runtime.namespace::text = 'eip155'::text THEN lower(meta.main_wallet::text)::character varying
            ELSE meta.main_wallet
        END::character varying(255) AS address,
    meta.history_sync_status,
    treasury.id AS wallet_id,
    runtime.namespace
   FROM wallet_meta meta
     JOIN chain_runtime_identities runtime ON runtime.blockchain_id = meta.blockchain_id
     JOIN wallets treasury ON treasury.meta_id = meta.id AND treasury.address::text = meta.main_wallet::text AND treasury.index = 0
  WHERE (runtime.namespace IN ('tron', 'xrpl', 'solana', 'eip155') OR runtime.namespace::text = 'bip122'::text AND meta.main_wallet::text ~ '^(bc|tb|bcrt)1[qp]'::text) AND NOT (EXISTS ( SELECT 1
           FROM chain_signer_bindings binding
          WHERE binding.blockchain_id = meta.blockchain_id AND
                CASE
                    WHEN runtime.namespace::text = 'eip155'::text THEN lower(binding.main_address::text) <> lower(meta.main_wallet::text)
                    ELSE binding.main_address::text <> meta.main_wallet::text
                END));

COMMIT;
