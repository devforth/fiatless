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

-- A Bitcoin hash is stored as Core spells it, 64 lowercase hex characters with no 0x, and a Solana signature or block
-- hash in base58: pkg/chainhash's spelling, which the writers now emit. The five CHECKs that pinned Bitcoin's 0x
-- spelling follow; no Solana column is checked for one since version 184 took the old sweep engine's tables.
--
-- No stored row is respelled, as versions 18 and 153 did not: event keys, effect keys and content digests embed the
-- hash, and the digests are a Go marshaller's output. A database that still holds a 0x-spelled Bitcoin or Solana hash
-- is refused by name; purge that network's ledger and lane rows and let the scanner read them again.
DO $spelling$
DECLARE
    found record;
    stale boolean;
BEGIN
    FOR found IN
        SELECT c.relname AS relation, a.attname AS column_name, family.namespace
          FROM pg_class AS c
          JOIN pg_namespace AS n ON n.oid = c.relnamespace
          JOIN pg_attribute AS a ON a.attrelid = c.oid
         CROSS JOIN (VALUES ('bip122'), ('solana')) AS family (namespace)
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND a.attnum > 0
           AND NOT a.attisdropped
           AND a.atttypid = 'text'::regtype
           AND a.attname ~ '(^|_)(hash|txid)$'
           AND EXISTS (SELECT 1 FROM pg_attribute AS network
                        WHERE network.attrelid = c.oid AND network.attname = 'blockchain_id'
                          AND NOT network.attisdropped)
         ORDER BY 1, 2, 3
    LOOP
        EXECUTE format(
            'SELECT EXISTS (SELECT 1 FROM public.%I AS row'
            '                JOIN public.chain_runtime_identities AS runtime'
            '                  ON runtime.blockchain_id = row.blockchain_id AND runtime.namespace = %L'
            '               WHERE row.%I ~ %L)',
            found.relation, found.namespace, found.column_name, '^0[xX]') INTO stale;
        IF stale THEN
            RAISE EXCEPTION '% hashes move to their own spelling, but public.%.% still holds one spelled 0x-style',
                found.namespace, found.relation, found.column_name
                USING ERRCODE = '55000',
                      HINT = 'Purge that network''s ledger and lane rows and let the scanner read them again: the event '
                             'keys and content digests embed the hash, so no statement can respell them.';
        END IF;
    END LOOP;
END;
$spelling$;

ALTER TABLE public.bitcoin_transaction_intents
    DROP CONSTRAINT bitcoin_transaction_intents_txid_check;
ALTER TABLE public.bitcoin_transaction_intents
    ADD CONSTRAINT bitcoin_transaction_intents_txid_check CHECK ((txid ~ '^[0-9a-f]{64}$'::text));

ALTER TABLE public.bitcoin_sweep_intents
    DROP CONSTRAINT bitcoin_sweep_intents_txid_check;
ALTER TABLE public.bitcoin_sweep_intents
    ADD CONSTRAINT bitcoin_sweep_intents_txid_check CHECK ((txid ~ '^[0-9a-f]{64}$'::text));

ALTER TABLE public.bitcoin_sweep_transaction_links
    DROP CONSTRAINT bitcoin_sweep_transaction_links_tx_hash_check;
ALTER TABLE public.bitcoin_sweep_transaction_links
    ADD CONSTRAINT bitcoin_sweep_transaction_links_tx_hash_check CHECK ((tx_hash ~ '^[0-9a-f]{64}$'::text));

ALTER TABLE public.bitcoin_utxos
    DROP CONSTRAINT ck_bitcoin_utxos_txid,
    DROP CONSTRAINT ck_bitcoin_utxos_spent_txid;
ALTER TABLE public.bitcoin_utxos
    ADD CONSTRAINT ck_bitcoin_utxos_txid
        CHECK (((txid ~ '^[0-9a-f]{64}$'::text) AND (txid <> repeat('0'::text, 64)))),
    ADD CONSTRAINT ck_bitcoin_utxos_spent_txid
        CHECK (((spent_by_txid IS NULL) OR (spent_by_txid ~ '^[0-9a-f]{64}$'::text)));

COMMIT;
