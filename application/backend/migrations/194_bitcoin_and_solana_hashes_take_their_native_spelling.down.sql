BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback: the five CHECKs pin Bitcoin's 0x spelling again, as the catalog held them before this version. The
-- evidence guard is the previous head's.
DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

ALTER TABLE public.bitcoin_transaction_intents
    DROP CONSTRAINT bitcoin_transaction_intents_txid_check;
ALTER TABLE public.bitcoin_transaction_intents
    ADD CONSTRAINT bitcoin_transaction_intents_txid_check CHECK ((txid ~ '^0x[0-9a-f]{64}$'::text));

ALTER TABLE public.bitcoin_sweep_intents
    DROP CONSTRAINT bitcoin_sweep_intents_txid_check;
ALTER TABLE public.bitcoin_sweep_intents
    ADD CONSTRAINT bitcoin_sweep_intents_txid_check CHECK ((txid ~ '^0x[0-9a-f]{64}$'::text));

ALTER TABLE public.bitcoin_sweep_transaction_links
    DROP CONSTRAINT bitcoin_sweep_transaction_links_tx_hash_check;
ALTER TABLE public.bitcoin_sweep_transaction_links
    ADD CONSTRAINT bitcoin_sweep_transaction_links_tx_hash_check CHECK ((tx_hash ~ '^0x[0-9a-f]{64}$'::text));

ALTER TABLE public.bitcoin_utxos
    DROP CONSTRAINT ck_bitcoin_utxos_txid,
    DROP CONSTRAINT ck_bitcoin_utxos_spent_txid;
ALTER TABLE public.bitcoin_utxos
    ADD CONSTRAINT ck_bitcoin_utxos_txid
        CHECK (((txid ~ '^0x[0-9a-f]{64}$'::text) AND (txid <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text))),
    ADD CONSTRAINT ck_bitcoin_utxos_spent_txid
        CHECK (((spent_by_txid IS NULL) OR (spent_by_txid ~ '^0x[0-9a-f]{64}$'::text)));

COMMIT;
