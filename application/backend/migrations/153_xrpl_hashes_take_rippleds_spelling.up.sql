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

-- An XRPL transaction or ledger hash is spelled as rippled spells it: 64 uppercase hex characters, no 0x.
--
-- pkg/chainhash already declared that spelling for XRPL, while the XRPL writers kept "0x" + lowercase.
-- Merchants met a tx_hash that rippled's tx method refuses with notImpl and no explorer names; the
-- writers now go through pkg/chainhash, and the two CHECKs that pinned the old spelling for XRPL rows follow, found in
-- pg_catalog and restated from its text with only their XRPL rule changed. Every other XRPL hash column was only ever
-- CHECKed non-empty.
--
-- No rewrite of stored rows, as version 18 did for Tron: chain_events.event_key embeds the hash ('xrpl:' + hash) and
-- the content digests are a Go marshaller's output, so SQL cannot respell them. A database that still holds an XRPL
-- hash in the old spelling is refused by name; purge its XRPL ledger and lane rows and let the scanner read them again.

DO $spelling$
DECLARE
    found record;
    stale boolean;
BEGIN
    FOR found IN
        SELECT c.relname AS relation, a.attname AS column_name
          FROM pg_class AS c
          JOIN pg_namespace AS n ON n.oid = c.relnamespace
          JOIN pg_attribute AS a ON a.attrelid = c.oid
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND a.attnum > 0
           AND NOT a.attisdropped
           AND a.atttypid = 'text'::regtype
           AND a.attname ~ '(^|_)hash$'
           AND EXISTS (SELECT 1 FROM pg_attribute AS network
                        WHERE network.attrelid = c.oid AND network.attname = 'blockchain_id'
                          AND NOT network.attisdropped)
         ORDER BY 1, 2
    LOOP
        EXECUTE format(
            'SELECT EXISTS (SELECT 1 FROM public.%I AS row'
            '                JOIN public.chain_runtime_identities AS runtime'
            '                  ON runtime.blockchain_id = row.blockchain_id AND runtime.namespace = %L'
            '               WHERE row.%I ~ %L)',
            found.relation, 'xrpl', found.column_name, '^0[xX]') INTO stale;
        IF stale THEN
            RAISE EXCEPTION 'XRPL hashes move to rippled''s spelling, but public.%.% still holds one spelled 0x-style',
                found.relation, found.column_name
                USING ERRCODE = '55000',
                      HINT = 'Purge the XRPL ledger and lane rows and let the scanner read them again: the event keys '
                             'and content digests embed the hash, so no statement can respell them.';
        END IF;
    END LOOP;
END;
$spelling$;

ALTER TABLE public.xrpl_sweep_transaction_intents
    DROP CONSTRAINT xrpl_sweep_transaction_intents_transaction_hash_check;

ALTER TABLE public.xrpl_sweep_transaction_intents
    ADD CONSTRAINT xrpl_sweep_transaction_intents_transaction_hash_check
    CHECK (((transaction_hash ~ '^[0-9A-F]{64}$'::text) AND (transaction_hash <> repeat('0'::text, 64))));

ALTER TABLE public.evm_sweep_native_plans
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_shape;

ALTER TABLE public.evm_sweep_native_plans
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_shape
    CHECK (((((fee_mode)::text = 'none'::text) AND ((fee_policy)::text = 'none'::text) AND ((fee_provider)::text = ''::text) AND (fee_policy_digest = ''::text) AND (fee_observed_block_position = 0) AND (fee_observed_block_hash = ''::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = (0)::numeric)) OR (((fee_mode)::text = 'legacy'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit > 0) AND (legacy_gas_price_atomic > (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = (((gas_limit)::numeric * legacy_gas_price_atomic) + rollup_fee_atomic))) OR (((fee_mode)::text = 'eip1559'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (gas_limit > 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic > (0)::numeric) AND (max_fee_per_gas_atomic >= max_priority_fee_atomic) AND (maximum_fee_atomic = (((gas_limit)::numeric * max_fee_per_gas_atomic) + rollup_fee_atomic))) OR (((fee_mode)::text = 'tron_resource'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'solana_lamports'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'xrpl_drops'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^[0-9A-F]{64}$'::text) AND (fee_observed_block_hash <> '0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric))));

COMMIT;
