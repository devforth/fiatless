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

-- Rollback: the previous version's catalog, data included, behind the previous head's evidence guard.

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
        ELSIF relation = 'payout_approval_settings' THEN
            -- Configuration, not evidence: the rollback of the migration that made it drops it with its table.
            occupied := FALSE;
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

CREATE TABLE public.solana_transaction_intents (
    signed_transaction_intent_id uuid CONSTRAINT solana_transaction_intents_signed_transaction_intent_i_not_null NOT NULL,
    withdrawal_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    last_valid_block_height bigint NOT NULL,
    signed_at_block_height bigint NOT NULL,
    token_mint text,
    rent_lamports bigint DEFAULT 0 NOT NULL,
    fee_payer_address text,
    CONSTRAINT ck_solana_transaction_intents_asset_shape CHECK ((((token_mint IS NULL) AND (rent_lamports = 0)) OR (token_mint IS NOT NULL))),
    CONSTRAINT ck_solana_transaction_intents_window CHECK (((last_valid_block_height > signed_at_block_height) AND (last_valid_block_height <= (signed_at_block_height + 150)))),
    CONSTRAINT solana_transaction_intents_last_valid_block_height_check CHECK ((last_valid_block_height > 0)),
    CONSTRAINT solana_transaction_intents_rent_lamports_check CHECK (((rent_lamports >= 0) AND (rent_lamports <= 100000000))),
    CONSTRAINT solana_transaction_intents_signed_at_block_height_check CHECK ((signed_at_block_height > 0)),
    CONSTRAINT solana_transaction_intents_token_mint_check CHECK ((token_mint ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'::text))
);
CREATE TABLE public.tron_transaction_intents (
    signed_transaction_intent_id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    expiration timestamp(6) with time zone NOT NULL,
    contract_address text,
    CONSTRAINT tron_transaction_intents_contract_address_check CHECK (((contract_address IS NULL) OR (contract_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'::text)))
);
CREATE TABLE public.xrpl_transaction_intents (
    signed_transaction_intent_id uuid NOT NULL,
    withdrawal_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    account_sequence bigint NOT NULL,
    last_ledger_sequence bigint NOT NULL,
    source_address text NOT NULL,
    destination_address text NOT NULL,
    amount_drops bigint,
    fee_drops bigint NOT NULL,
    issued_currency text,
    issued_issuer text,
    issued_value numeric,
    CONSTRAINT ck_xrpl_transaction_intents_issued_currency CHECK (((issued_currency IS NULL) OR ((issued_currency <> 'XRP'::text) AND ((length(issued_currency) = 3) OR (issued_currency ~ '^[0-9A-F]{40}$'::text))))),
    CONSTRAINT ck_xrpl_transaction_intents_issued_issuer CHECK (((issued_issuer IS NULL) OR (issued_issuer ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text))),
    CONSTRAINT ck_xrpl_transaction_intents_issued_value CHECK (((issued_value IS NULL) OR ((issued_value > (0)::numeric) AND ((issued_value)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text]))))),
    CONSTRAINT ck_xrpl_transaction_intents_one_amount CHECK ((((amount_drops IS NOT NULL) AND (issued_currency IS NULL) AND (issued_issuer IS NULL) AND (issued_value IS NULL)) OR ((amount_drops IS NULL) AND (issued_currency IS NOT NULL) AND (issued_issuer IS NOT NULL) AND (issued_value IS NOT NULL)))),
    CONSTRAINT xrpl_transaction_intents_account_sequence_check CHECK (((account_sequence > 0) AND (account_sequence <= '4294967295'::bigint))),
    CONSTRAINT xrpl_transaction_intents_amount_drops_check CHECK (((amount_drops > 0) AND (amount_drops <= '100000000000000000'::bigint))),
    CONSTRAINT xrpl_transaction_intents_check CHECK (((destination_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text) AND (destination_address <> source_address))),
    CONSTRAINT xrpl_transaction_intents_fee_drops_check CHECK (((fee_drops > 0) AND (fee_drops <= 1000000000))),
    CONSTRAINT xrpl_transaction_intents_last_ledger_sequence_check CHECK (((last_ledger_sequence > 0) AND (last_ledger_sequence <= '4294967295'::bigint))),
    CONSTRAINT xrpl_transaction_intents_source_address_check CHECK ((source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'::text))
);
COMMENT ON TABLE public.tron_transaction_intents IS 'Immutable signed parameters of one Tron outbound transaction. The expiration is the durable proof that a transaction can no longer be included, which is what replaces the EVM nonce for resolving an ambiguous send.';
COMMENT ON COLUMN public.xrpl_transaction_intents.issued_value IS 'The exact decimal value signed into the Payment Amount object. NUMERIC without a typmod: an issued amount has no fixed scale.';

INSERT INTO public.tron_transaction_intents (signed_transaction_intent_id, withdrawal_id, blockchain_id,
    expiration, contract_address)
SELECT id, withdrawal_id, blockchain_id,
       tron_expiration, tron_contract_address
  FROM public.signed_transaction_intents WHERE protocol = 'tron';
INSERT INTO public.xrpl_transaction_intents (signed_transaction_intent_id, withdrawal_id, blockchain_id,
    account_sequence, last_ledger_sequence, source_address, destination_address, amount_drops, fee_drops, issued_currency, issued_issuer, issued_value)
SELECT id, withdrawal_id, blockchain_id,
       xrpl_account_sequence, xrpl_last_ledger_sequence, xrpl_source_address, xrpl_destination_address, xrpl_amount_drops, xrpl_fee_drops, xrpl_issued_currency, xrpl_issued_issuer, xrpl_issued_value
  FROM public.signed_transaction_intents WHERE protocol = 'xrpl';
INSERT INTO public.solana_transaction_intents (signed_transaction_intent_id, withdrawal_id, blockchain_id,
    last_valid_block_height, signed_at_block_height, token_mint, rent_lamports, fee_payer_address)
SELECT id, withdrawal_id, blockchain_id,
       solana_last_valid_block_height, solana_signed_at_block_height, solana_token_mint, solana_rent_lamports, solana_fee_payer_address
  FROM public.signed_transaction_intents WHERE protocol = 'solana';

DROP TRIGGER signed_transaction_intents_xrpl_guard ON public.signed_transaction_intents;
DROP TRIGGER signed_transaction_intents_tron_guard ON public.signed_transaction_intents;
DROP TRIGGER signed_transaction_intents_solana_guard ON public.signed_transaction_intents;

-- Each column takes its checks, its comment and its index with it.
ALTER TABLE public.signed_transaction_intents
    DROP COLUMN tron_expiration,
    DROP COLUMN tron_contract_address,
    DROP COLUMN xrpl_account_sequence,
    DROP COLUMN xrpl_last_ledger_sequence,
    DROP COLUMN xrpl_source_address,
    DROP COLUMN xrpl_destination_address,
    DROP COLUMN xrpl_amount_drops,
    DROP COLUMN xrpl_fee_drops,
    DROP COLUMN xrpl_issued_currency,
    DROP COLUMN xrpl_issued_issuer,
    DROP COLUMN xrpl_issued_value,
    DROP COLUMN solana_last_valid_block_height,
    DROP COLUMN solana_signed_at_block_height,
    DROP COLUMN solana_token_mint,
    DROP COLUMN solana_rent_lamports,
    DROP COLUMN solana_fee_payer_address,
    DROP CONSTRAINT signed_transaction_intents_tx_hash_check,
    ADD CONSTRAINT signed_transaction_intents_tx_hash_check CHECK ((btrim(tx_hash) <> ''::text));

ALTER TABLE ONLY public.solana_transaction_intents
    ADD CONSTRAINT solana_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);
ALTER TABLE ONLY public.tron_transaction_intents
    ADD CONSTRAINT tron_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);
ALTER TABLE ONLY public.solana_transaction_intents
    ADD CONSTRAINT uq_solana_transaction_intents_identity UNIQUE (signed_transaction_intent_id, withdrawal_id, blockchain_id);
ALTER TABLE ONLY public.tron_transaction_intents
    ADD CONSTRAINT uq_tron_transaction_intents_identity UNIQUE (signed_transaction_intent_id, withdrawal_id, blockchain_id);
ALTER TABLE ONLY public.xrpl_transaction_intents
    ADD CONSTRAINT uq_xrpl_transaction_intents_identity UNIQUE (signed_transaction_intent_id, withdrawal_id, blockchain_id);
ALTER TABLE ONLY public.xrpl_transaction_intents
    ADD CONSTRAINT xrpl_transaction_intents_pkey PRIMARY KEY (signed_transaction_intent_id);
ALTER TABLE ONLY public.solana_transaction_intents
    ADD CONSTRAINT fk_solana_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id) REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.tron_transaction_intents
    ADD CONSTRAINT fk_tron_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id) REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.xrpl_transaction_intents
    ADD CONSTRAINT fk_xrpl_transaction_intents_intent FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id) REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.solana_transaction_intents
    ADD CONSTRAINT solana_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.tron_transaction_intents
    ADD CONSTRAINT tron_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;
ALTER TABLE ONLY public.xrpl_transaction_intents
    ADD CONSTRAINT xrpl_transaction_intents_blockchain_id_fkey FOREIGN KEY (blockchain_id) REFERENCES public.blockchains(id) ON DELETE RESTRICT;
CREATE INDEX idx_solana_transaction_intents_expiry ON public.solana_transaction_intents USING btree (last_valid_block_height, signed_transaction_intent_id);
CREATE INDEX idx_solana_transaction_intents_withdrawal ON public.solana_transaction_intents USING btree (withdrawal_id, last_valid_block_height DESC);
CREATE INDEX idx_tron_transaction_intents_expiration ON public.tron_transaction_intents USING btree (expiration, signed_transaction_intent_id);
CREATE INDEX idx_tron_transaction_intents_withdrawal ON public.tron_transaction_intents USING btree (withdrawal_id, expiration DESC);
CREATE INDEX idx_xrpl_transaction_intents_expiry ON public.xrpl_transaction_intents USING btree (last_ledger_sequence, signed_transaction_intent_id);
CREATE INDEX idx_xrpl_transaction_intents_sequence ON public.xrpl_transaction_intents USING btree (blockchain_id, source_address, account_sequence);
CREATE INDEX idx_xrpl_transaction_intents_withdrawal ON public.xrpl_transaction_intents USING btree (withdrawal_id, last_ledger_sequence DESC);

CREATE OR REPLACE FUNCTION public.validate_signed_transaction_intent()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    current_status VARCHAR(16);
    current_fence BIGINT;
    current_owner VARCHAR(255);
    current_lease_expires_at TIMESTAMPTZ;
    nonce_status VARCHAR(32);
    nonce_withdrawal_fence BIGINT;
    nonce_owner VARCHAR(255);
    allocated_nonce NUMERIC;
    allocated_address TEXT;
BEGIN
    SELECT status, lease_fencing_token, lease_owner, lease_expires_at
      INTO current_status, current_fence, current_owner, current_lease_expires_at
      FROM withdrawals
     WHERE id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id
       AND chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR current_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_owner IS DISTINCT FROM NEW.signed_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'signed transaction intent was created by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;
    IF NEW.protocol = 'evm' THEN
        SELECT status, withdrawal_fencing_token, allocated_by, nonce, address
          INTO nonce_status, nonce_withdrawal_fence, nonce_owner, allocated_nonce, allocated_address
          FROM evm_nonce_allocations
         WHERE id = NEW.evm_nonce_allocation_id
           AND withdrawal_id = NEW.withdrawal_id
           AND blockchain_id = NEW.blockchain_id;
        IF NOT FOUND OR nonce_status NOT IN ('allocated', 'reconciliation_required') OR
           nonce_withdrawal_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
           nonce_owner IS DISTINCT FROM NEW.signed_by THEN
            RAISE EXCEPTION 'signed EVM transaction requires its live immutable nonce allocation'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.protocol_identity ->> 'nonce' IS DISTINCT FROM allocated_nonce::text OR
           NEW.protocol_identity ->> 'from_address' IS DISTINCT FROM allocated_address THEN
            RAISE EXCEPTION 'signed EVM protocol identity must match allocated nonce and source address'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.tx_hash !~ '^0x[0-9a-f]{64}$' THEN
            RAISE EXCEPTION 'signed EVM transaction hash must be canonical lowercase 32-byte hex'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.validate_new_tron_transaction_intent()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    intent_signed_at TIMESTAMPTZ;
    withdrawal_asset UUID;
    asset_standard TEXT;
    asset_contract TEXT;
    live_intent UUID;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.blockchain_id, intent.chain_asset_id,
           intent.signed_at
      INTO intent_protocol, intent_withdrawal, intent_blockchain, intent_asset,
           intent_signed_at
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Tron transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'tron' THEN
        RAISE EXCEPTION 'Tron transaction intent must describe a tron protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Tron transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;

    -- Tron takes an expiration at most a day past the transaction's time, which is its signing time.
    IF NEW.expiration > intent_signed_at + interval '24 hours' THEN
        RAISE EXCEPTION 'a Tron intent expires at most a day after it was signed'
            USING ERRCODE = '23514', CONSTRAINT = 'tron_intent_expires_within_a_day';
    END IF;

    -- A native transfer carries no contract; a token transfer must name the
    -- exact contract of the withdrawal's own asset. Sending a different token
    -- than the one reserved would move value the ledger never held.
    SELECT withdrawal.chain_asset_id INTO withdrawal_asset
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'Tron transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard, asset.identity ->> 'contract_address'
      INTO asset_standard, asset_contract
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Tron transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;
    IF asset_standard = 'native' THEN
        IF NEW.contract_address IS NOT NULL THEN
            RAISE EXCEPTION 'native Tron transfer must not name a contract'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'tron_trc20' THEN
        IF NEW.contract_address IS DISTINCT FROM asset_contract THEN
            RAISE EXCEPTION 'Tron token transfer must name its own asset contract'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'Tron withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- The single-send rule, and the reason this table exists. A previous intent
    -- blocks a new signing unless it is provably dead. Three arms, each closing
    -- a different way a second signed transaction could join the first on chain:
    --
    --   1. its inclusion window is still open, so a node could still accept it;
    --   2. a send is in flight right now, so its outcome is not yet observed;
    --   3. it already reached the chain, whatever a node replied at the time.
    --
    -- An ambiguous or even accepted send that expired without ever appearing is
    -- deliberately NOT blocking: expiration is Tron's definitive proof that a
    -- transaction can no longer be included, and refusing to re-sign after it
    -- would strand the withdrawal forever.
    SELECT previous.signed_transaction_intent_id
      INTO live_intent
      FROM public.tron_transaction_intents AS previous
      JOIN public.signed_transaction_intents AS previous_intent
        ON previous_intent.id = previous.signed_transaction_intent_id
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.signed_transaction_intent_id <> NEW.signed_transaction_intent_id
       AND (
           previous.expiration > clock_timestamp() OR
           EXISTS (
               SELECT 1
                 FROM public.outbound_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id =
                      previous.signed_transaction_intent_id
                  AND attempt.status = 'started'
           ) OR
           EXISTS (
               SELECT 1
                 FROM public.chain_transactions AS landed
                WHERE landed.blockchain_id = previous_intent.blockchain_id
                  AND landed.tx_hash = previous_intent.tx_hash
                  AND landed.state <> 'reverted'
           )
       )
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'Tron withdrawal % already has a signed transaction that can still be included (%)',
            NEW.withdrawal_id, live_intent
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.validate_new_xrpl_transaction_intent()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    withdrawal_asset UUID;
    withdrawal_amount NUMERIC;
    asset_standard TEXT;
    asset_currency TEXT;
    asset_issuer TEXT;
    source_refusal TEXT;
    destination_refusal TEXT;
    spendable BIGINT;
    conflicting_intent UUID;
    conflicting_sequence BIGINT;
    conflicting_hash TEXT;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.blockchain_id, intent.chain_asset_id
      INTO intent_protocol, intent_withdrawal, intent_blockchain, intent_asset
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'xrpl' THEN
        RAISE EXCEPTION 'XRPL transaction intent must describe an xrpl protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'XRPL transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;

    SELECT withdrawal.chain_asset_id, withdrawal.amount
      INTO withdrawal_asset, withdrawal_amount
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'XRPL transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard,
           asset.identity ->> 'currency',
           asset.identity ->> 'issuer'
      INTO asset_standard, asset_currency, asset_issuer
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;

    IF asset_standard = 'native' THEN
        IF NEW.amount_drops IS NULL THEN
            RAISE EXCEPTION 'a native XRPL intent must carry a drops amount'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'xrpl_issued' THEN
        IF NEW.issued_value IS NULL THEN
            RAISE EXCEPTION 'an XRPL issued-currency intent must carry an issued amount'
                USING ERRCODE = '23514';
        END IF;
        -- The signed Amount object must name the asset the withdrawal is FOR.
        -- Two issuers' 'USD' are different money; a signature naming the wrong
        -- one would pay the customer in an asset nobody owes them, out of a
        -- balance this deployment never held.
        IF NEW.issued_currency IS DISTINCT FROM asset_currency OR
           NEW.issued_issuer IS DISTINCT FROM asset_issuer THEN
            RAISE EXCEPTION
                'XRPL issued intent signs %/% but the withdrawal is for %/%',
                NEW.issued_currency, NEW.issued_issuer, asset_currency, asset_issuer
                USING ERRCODE = '23514';
        END IF;
        IF NEW.issued_value IS DISTINCT FROM withdrawal_amount THEN
            RAISE EXCEPTION
                'XRPL issued intent signs % but the withdrawal is for %',
                NEW.issued_value, withdrawal_amount
                USING ERRCODE = '23514';
        END IF;

        -- Each refusal by name. An operator who has to provision a trust line
        -- has a different job from one who has to get authorized or raise a
        -- limit, and a single 'cannot pay' would tell them none of it.
        source_refusal := public.xrpl_trust_line_refusal(
            NEW.blockchain_id, NEW.source_address, withdrawal_asset,
            NEW.issued_value, 'send');
        IF source_refusal IS NOT NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % %',
                NEW.source_address, source_refusal
                USING ERRCODE = '55000';
        END IF;
        destination_refusal := public.xrpl_trust_line_refusal(
            NEW.blockchain_id, NEW.destination_address, withdrawal_asset,
            NEW.issued_value, 'receive');
        IF destination_refusal IS NOT NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: destination % %',
                NEW.destination_address, destination_refusal
                USING ERRCODE = '55000';
        END IF;

        -- The fee is XRP even when the payment is not, and it must come from
        -- OUTSIDE the account's reserve. An account whose whole balance is
        -- reserve holds a full IOU balance it cannot move at all.
        spendable := public.xrpl_account_spendable_drops(
            NEW.blockchain_id, NEW.source_address);
        IF spendable IS NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % has no observed XRP reserve state',
                NEW.source_address
                USING ERRCODE = '55000';
        END IF;
        IF spendable < NEW.fee_drops THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % has % spendable drops and the fee is %',
                NEW.source_address, spendable, NEW.fee_drops
                USING ERRCODE = '55000';
        END IF;
    ELSE
        RAISE EXCEPTION 'XRPL withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- THE SINGLE-SEND RULE, per signing: each at another sequence must be past its window, and none may have landed.
    SELECT previous.signed_transaction_intent_id, previous.account_sequence
      INTO conflicting_intent, conflicting_sequence
      FROM public.xrpl_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.account_sequence IS DISTINCT FROM NEW.account_sequence
       AND (NOT EXISTS (
                SELECT 1
                  FROM public.chain_sync_checkpoints AS checkpoint
                 WHERE checkpoint.blockchain_id = previous.blockchain_id
                   AND checkpoint.stream = 'live:xrpl:canonical:v1'
                   AND checkpoint.halted_at IS NULL
                   AND checkpoint.scanner_stale IS FALSE
                   AND checkpoint.last_error IS NULL
                   -- One past the last ledger: the scanner may still rewind that one.
                   AND checkpoint.next_position > previous.last_ledger_sequence + 1)
            OR EXISTS (
                SELECT 1
                  FROM public.signed_transaction_intents AS signed
                  JOIN public.chain_transactions AS landed
                    ON landed.blockchain_id = signed.blockchain_id
                   AND landed.tx_hash = signed.tx_hash
                   AND landed.state <> 'reverted'
                 WHERE signed.withdrawal_id = NEW.withdrawal_id
                   AND signed.blockchain_id = NEW.blockchain_id
                   AND signed.protocol = 'xrpl'))
     LIMIT 1;
    IF FOUND THEN
        SELECT landed.tx_hash INTO conflicting_hash
          FROM public.signed_transaction_intents AS signed
          JOIN public.chain_transactions AS landed
            ON landed.blockchain_id = signed.blockchain_id
           AND landed.tx_hash = signed.tx_hash
         WHERE signed.withdrawal_id = NEW.withdrawal_id
           AND signed.blockchain_id = NEW.blockchain_id
           AND signed.protocol = 'xrpl'
         LIMIT 1;
        IF conflicting_hash IS NOT NULL THEN
            RAISE EXCEPTION
                'withdrawal % already has signed intent % at sequence % whose transaction % is on chain; that signing consumed its sequence and paying again would pay twice',
                NEW.withdrawal_id, conflicting_intent, conflicting_sequence,
                conflicting_hash
                USING ERRCODE = '55000';
        END IF;
        RAISE EXCEPTION
            'withdrawal % already has signed intent % at sequence % whose ledger window is still open as far as this deployment has ingested; reuse that sequence, or wait until the canonical lane has read past its LastLedgerSequence',
            NEW.withdrawal_id, conflicting_intent, conflicting_sequence
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.validate_new_solana_transaction_intent()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    withdrawal_asset UUID;
    asset_standard TEXT;
    asset_mint TEXT;
    live_intent UUID;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.blockchain_id, intent.chain_asset_id
      INTO intent_protocol, intent_withdrawal, intent_blockchain, intent_asset
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Solana transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'solana' THEN
        RAISE EXCEPTION 'Solana transaction intent must describe a solana protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Solana transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;

    SELECT withdrawal.chain_asset_id INTO withdrawal_asset
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'Solana transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard, asset.identity ->> 'mint'
      INTO asset_standard, asset_mint
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Solana transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;

    -- The asset decides the shape, and the shape is not the signer's to choose.
    -- A native withdrawal signed as a token transfer would move a token the
    -- ledger is holding SOL against, and the reverse moves SOL against a token
    -- hold. Both settle, and both settle the wrong account.
    IF asset_standard = 'native' THEN
        IF NEW.token_mint IS NOT NULL THEN
            RAISE EXCEPTION 'a native Solana intent names no mint'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'solana_spl' THEN
        IF NEW.token_mint IS NULL THEN
            RAISE EXCEPTION 'an SPL Solana intent must carry its mint'
                USING ERRCODE = '23514';
        END IF;
        -- Compared EXACTLY. A mint is base58 and case significant, and the
        -- allowlisted identity is the only spelling the decoder will ever match,
        -- so an intent naming a different one describes a transfer this system
        -- would never see land.
        IF asset_mint IS NULL OR NEW.token_mint <> asset_mint THEN
            RAISE EXCEPTION
                'Solana intent mint % is not the withdrawal asset''s mint', NEW.token_mint
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'Solana withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- The treasury pays the fee of every Solana send of ours, a sweep's too.
    IF NOT EXISTS (
        SELECT 1 FROM public.chain_signer_bindings AS signer
         WHERE signer.blockchain_id = NEW.blockchain_id AND signer.main_address = NEW.fee_payer_address) THEN
        RAISE EXCEPTION 'a Solana intent''s fee payer is its network''s treasury, not %',
            NEW.fee_payer_address
            USING ERRCODE = '23514', CONSTRAINT = 'solana_fee_payer_is_the_treasury';
    END IF;

    -- THE SINGLE-SEND RULE, and it is Tron's rather than EVM's.
    --
    -- Solana has no nonce. Two signings commit to different blockhashes and are
    -- two independently includable transactions — the cluster will happily accept
    -- both, and the withdrawal is paid twice. Nothing on chain prevents it, so
    -- this refusal is the only thing that does.
    --
    -- A second intent needs BOTH of the arms below to pass. The first is the
    -- CLOSED window: once the cluster's block height has passed the previous
    -- last_valid_block_height, its blockhash has aged out and no validator will
    -- ever accept it again, so re-signing is the only thing that can move the
    -- withdrawal — refusing after that would strand it forever.
    SELECT previous.signed_transaction_intent_id
      INTO live_intent
      FROM public.solana_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       -- Past the expiry by the 32 blocks the scanner may rewind, as the absence proof waits (version 146).
       AND previous.last_valid_block_height + 32 >= NEW.signed_at_block_height
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % whose blockhash is still valid; wait for block height %',
            NEW.withdrawal_id, live_intent, NEW.signed_at_block_height
            USING ERRCODE = '55000';
    END IF;

    -- AND the closed window is not, by itself, permission to sign again.
    --
    -- A window closes whether the transaction was included or not, and this
    -- database learns which only when ingestion reaches the block. An expired
    -- intent that is already ON CHAIN has been paid; signing a second one pays
    -- the withdrawal twice, and no expiry check can see that. The recovery
    -- worker holds the same rule, but it holds it in a query it could be
    -- changed to skip — this is the one place a second payment cannot get past.
    SELECT landed_intent.id
      INTO live_intent
      FROM public.signed_transaction_intents AS landed_intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = landed_intent.blockchain_id
       AND landed.tx_hash = landed_intent.tx_hash
     WHERE landed_intent.withdrawal_id = NEW.withdrawal_id
       AND landed_intent.protocol = 'solana'
       AND landed.state <> 'reverted'
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % on chain; it cannot be signed again',
            NEW.withdrawal_id, live_intent
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.tron_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid)
 RETURNS boolean
 LANGUAGE sql
 STABLE
 SET search_path TO 'pg_catalog', 'public'
AS $function$
    SELECT EXISTS (
               SELECT 1
                 FROM public.tron_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.tron_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND NOT public.tron_chain_time_has_passed(intent.blockchain_id, intent.expiration)
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                 JOIN public.chain_transactions AS landed
                   ON landed.blockchain_id = signed.blockchain_id
                  AND landed.tx_hash = signed.tx_hash
                  AND landed.state <> 'reverted'
                WHERE signed.withdrawal_id = checked_withdrawal_id
                  AND signed.blockchain_id = checked_blockchain_id
                  AND signed.protocol = 'tron'
           );
$function$;

CREATE OR REPLACE FUNCTION public.xrpl_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid)
 RETURNS boolean
 LANGUAGE sql
 STABLE
 SET search_path TO 'pg_catalog', 'public'
AS $function$
    SELECT EXISTS (
               SELECT 1
                 FROM public.xrpl_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.xrpl_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND NOT EXISTS (
                          SELECT 1
                            FROM public.chain_sync_checkpoints AS checkpoint
                           WHERE checkpoint.blockchain_id = intent.blockchain_id
                             AND checkpoint.stream = 'live:xrpl:canonical:v1'
                             AND checkpoint.halted_at IS NULL
                             AND checkpoint.scanner_stale IS FALSE
                             AND checkpoint.last_error IS NULL
                             -- One past the last ledger: the scanner may still rewind that one.
                             AND checkpoint.next_position > intent.last_ledger_sequence + 1
                      )
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                 JOIN public.chain_transactions AS landed
                   ON landed.blockchain_id = signed.blockchain_id
                  AND landed.tx_hash = signed.tx_hash
                  AND landed.state <> 'reverted'
                WHERE signed.withdrawal_id = checked_withdrawal_id
                  AND signed.blockchain_id = checked_blockchain_id
                  AND signed.protocol = 'xrpl'
           );
$function$;

CREATE OR REPLACE FUNCTION public.solana_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid)
 RETURNS boolean
 LANGUAGE sql
 STABLE
 SET search_path TO 'pg_catalog', 'public'
AS $function$
    SELECT EXISTS (
               SELECT 1
                 FROM public.solana_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.solana_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND NOT EXISTS (
                          SELECT 1
                            FROM public.chain_sync_checkpoints AS checkpoint
                            JOIN public.chain_blocks AS block
                              ON block.id = checkpoint.last_block_id
                             AND block.blockchain_id = checkpoint.blockchain_id
                             AND block.status = 'canonical'
                           WHERE checkpoint.blockchain_id = intent.blockchain_id
                             AND checkpoint.stream = 'live:solana:canonical:v1'
                             AND checkpoint.halted_at IS NULL
                             AND checkpoint.scanner_stale IS FALSE
                             AND checkpoint.last_error IS NULL
                             AND (block.metadata->>'block_height')::bigint > intent.last_valid_block_height + 32
                      )
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                 JOIN public.chain_transactions AS landed
                   ON landed.blockchain_id = signed.blockchain_id
                  AND landed.tx_hash = signed.tx_hash
                  AND landed.state <> 'reverted'
                WHERE signed.withdrawal_id = checked_withdrawal_id
                  AND signed.blockchain_id = checked_blockchain_id
                  AND signed.protocol = 'solana'
           );
$function$;

CREATE OR REPLACE FUNCTION public.validate_project_asset_posting_reference()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    referenced_amount NUMERIC;
    referenced_direction VARCHAR(8);
    referenced_project UUID;
    withdrawal_asset UUID;
    withdrawal_transaction_id UUID;
    withdrawal_status VARCHAR(16);
    withdrawal_failure_code VARCHAR(100);
    withdrawal_destination TEXT;
    withdrawal_asset_standard VARCHAR(32);
    withdrawal_asset_decimals INTEGER;
    transaction_fee NUMERIC;
    transaction_raw_fee TEXT;
    transaction_state VARCHAR(16);
    transaction_succeeded BOOLEAN;
    transaction_sender TEXT;
    signer_main_address TEXT;
    native_decimals INTEGER;
    expected_purpose VARCHAR(16);
    network_namespace TEXT;
    fee_event_kind TEXT;
    folds_case BOOLEAN;
    sender_proved BOOLEAN;
BEGIN
    CASE NEW.source_type
    WHEN 'chain_effect' THEN
        SELECT effect.amount,
               CASE WHEN effect.amount > 0 THEN 'credit' ELSE 'debit' END
          INTO referenced_amount, referenced_direction
          FROM chain_effects effect
          JOIN chain_events event
            ON event.id = effect.event_id
           AND event.blockchain_id = effect.blockchain_id
         WHERE effect.id = NEW.chain_effect_id
           AND effect.blockchain_id = NEW.blockchain_id
           AND effect.chain_asset_id = NEW.chain_asset_id
           AND event.status = 'canonical'
           AND event.finality IN ('confirmed', 'finalized');
        IF NOT FOUND OR abs(referenced_amount) IS DISTINCT FROM NEW.amount OR
           referenced_direction IS DISTINCT FROM NEW.direction THEN
            RAISE EXCEPTION 'chain-effect posting must match one canonical confirmed exact effect'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'withdrawal_settlement' THEN
        SELECT withdrawal.amount,
               withdrawal.chain_asset_id,
               withdrawal.chain_transaction_id,
               withdrawal.status,
               withdrawal.failure_code,
               withdrawal.destination_address,
               withdrawal_asset_definition.standard,
               withdrawal_asset_definition.decimals,
               transaction.fee,
               transaction.raw_fee,
               transaction.state,
               transaction.succeeded,
               transaction.sender_address,
               identity.namespace,
               signer.main_address
          INTO referenced_amount,
               withdrawal_asset,
               withdrawal_transaction_id,
               withdrawal_status,
               withdrawal_failure_code,
               withdrawal_destination,
               withdrawal_asset_standard,
               withdrawal_asset_decimals,
               transaction_fee,
               transaction_raw_fee,
               transaction_state,
               transaction_succeeded,
               transaction_sender,
               network_namespace,
               signer_main_address
          FROM withdrawals withdrawal
          JOIN chain_transactions transaction
            ON transaction.id = withdrawal.chain_transaction_id
           AND transaction.blockchain_id = withdrawal.blockchain_id
          JOIN chain_assets withdrawal_asset_definition
            ON withdrawal_asset_definition.id = withdrawal.chain_asset_id
           AND withdrawal_asset_definition.blockchain_id = withdrawal.blockchain_id
          LEFT JOIN public.chain_runtime_identities identity
            ON identity.blockchain_id = withdrawal.blockchain_id
          LEFT JOIN chain_signer_bindings signer
            ON signer.blockchain_id = withdrawal.blockchain_id
         WHERE withdrawal.id = NEW.withdrawal_id
           AND withdrawal.blockchain_id = NEW.blockchain_id;
        IF NOT FOUND OR transaction_state <> 'confirmed' OR NEW.direction <> 'debit' THEN
            RAISE EXCEPTION 'withdrawal settlement requires one confirmed chain transaction debit'
                USING ERRCODE = '23514';
        END IF;
        IF NOT EXISTS (
            SELECT 1
              FROM project_chain_transaction_roles visibility
             WHERE visibility.chain_transaction_id = withdrawal_transaction_id
               AND visibility.blockchain_id = NEW.blockchain_id
               AND visibility.role = 'withdrawal'
        ) THEN
            RAISE EXCEPTION 'withdrawal settlement requires transaction visibility with the withdrawal role'
                USING ERRCODE = '23514';
        END IF;
        -- The family decides every proof below: a network without one settles nothing.
        IF network_namespace IS NULL THEN
            RAISE EXCEPTION 'withdrawal settlement requires a canonical runtime identity'
                USING ERRCODE = '23514';
        END IF;

        IF NEW.role = 'principal' THEN
            expected_purpose := 'principal';
            IF withdrawal_status <> 'confirmed' OR
               NEW.chain_asset_id IS DISTINCT FROM withdrawal_asset OR
               NEW.amount IS DISTINCT FROM referenced_amount THEN
                RAISE EXCEPTION 'withdrawal principal settlement must match one confirmed withdrawal asset and amount exactly'
                    USING ERRCODE = '23514';
            END IF;
            IF network_namespace = 'eip155' AND (
               transaction_succeeded IS DISTINCT FROM TRUE OR
               signer_main_address IS NULL OR
               lower(transaction_sender) IS DISTINCT FROM lower(signer_main_address) OR
               withdrawal_asset_standard NOT IN ('native', 'evm_erc20')) THEN
                RAISE EXCEPTION 'EVM principal settlement requires a successful bound-signer transaction'
                    USING ERRCODE = '23514';
            END IF;
            -- Every family pays by its transfer: its paired effects, a shortfall beside its incident, or a ruling.
            IF NOT public.withdrawal_transfer_delivered(NEW.withdrawal_id, withdrawal_transaction_id) THEN
                RAISE EXCEPTION '% principal settlement requires exact canonical paired transfer effects',
                    CASE network_namespace WHEN 'eip155' THEN 'EVM' WHEN 'tron' THEN 'Tron'
                                           WHEN 'solana' THEN 'Solana' WHEN 'xrpl' THEN 'XRPL'
                                           WHEN 'bip122' THEN 'Bitcoin' ELSE network_namespace END
                    USING ERRCODE = '23514';
            END IF;
        ELSIF NEW.role = 'network_fee' THEN
            expected_purpose := 'network_fee';

            -- Only EVM folds case. base58check and bech32 are case-significant,
            -- so lower() on them produces a string no valid address equals and the
            -- comparison below would match nothing -- refusing a correct
            -- settlement for a reason nobody could read off the error.
            folds_case := network_namespace = 'eip155';

            -- Which chains express a fee as its own EFFECT, and which cannot.
            --
            -- EVM, Tron and Solana each emit a <namespace>_transaction_fee event
            -- carrying a fee effect on the payer, so the exact-effect proof below
            -- applies and is worth keeping. Two chains have no such effect on a
            -- settled withdrawal, and neither omission is an oversight:
            --
            --   bip122  On a UTXO chain NO ADDRESS pays the fee. It is the
            --           difference between inputs and outputs and the miner takes
            --           it, so there is nobody to attribute an effect to.
            --   xrpl    A successful payment's sender delta is amount+fee as one
            --           balance change; a lone fee effect appears only on a
            --           tec-class FAILURE, which is not this path.
            --
            -- For those two the fee equality check further down is the whole
            -- proof, and it is a good one: it compares the posting against the fee
            -- the canonical scanner recorded on the transaction itself.
            fee_event_kind := CASE network_namespace
                WHEN 'eip155' THEN 'evm_transaction_fee'
                WHEN 'tron' THEN 'tron_transaction_fee'
                WHEN 'solana' THEN 'solana_transaction_fee'
                ELSE NULL
            END;

            -- WHO SENT IT, on a chain that may have no sender.
            --
            -- An account-model transaction names its sender, so proving the
            -- bound signer sent it is a string comparison. A UTXO transaction
            -- has N inputs and no single sender at all — the Bitcoin decoder
            -- leaves sender_address NULL deliberately, because inventing one
            -- would be a fiction — so that comparison can never succeed and
            -- every Bitcoin settlement would be refused.
            --
            -- What Bitcoin CAN prove is stronger: an immutable
            -- bitcoin_transaction_intents row says this system signed exactly
            -- this txid for exactly this withdrawal, and migration 42 ties that
            -- intent to the reservation whose outpoints the transaction spends.
            -- "We signed it" is a better fact than "the sender field matches".
            IF network_namespace = 'bip122' THEN
                sender_proved := EXISTS (
                    SELECT 1
                      FROM public.bitcoin_transaction_intents AS intent
                      JOIN public.chain_transactions AS spend
                        ON spend.id = withdrawal_transaction_id
                       AND spend.blockchain_id = NEW.blockchain_id
                     WHERE intent.withdrawal_id = NEW.withdrawal_id
                       AND intent.blockchain_id = NEW.blockchain_id
                       AND intent.txid = spend.tx_hash
                ) OR (
                    -- A restore lost the intent: a recovery matched the payout to this transfer, every coin of which
                    -- was the treasury's, so the treasury paid its whole fee.
                    EXISTS (
                        SELECT 1
                          FROM public.recovery_outflow_decisions AS decision
                         WHERE decision.withdrawal_id = NEW.withdrawal_id
                           AND decision.chain_transaction_id = withdrawal_transaction_id
                           AND decision.decision = 'payout'
                    ) AND NOT EXISTS (
                        SELECT 1
                          FROM public.chain_events AS event
                          JOIN public.chain_effects AS spent
                            ON spent.event_id = event.id
                           AND spent.blockchain_id = event.blockchain_id
                         WHERE event.chain_transaction_id = withdrawal_transaction_id
                           AND event.blockchain_id = NEW.blockchain_id
                           AND event.status = 'canonical'
                           AND spent.amount < 0
                           AND spent.address IS DISTINCT FROM signer_main_address
                    )
                );
            ELSE
                sender_proved := signer_main_address IS NOT NULL AND
                    (CASE WHEN folds_case THEN lower(transaction_sender)
                          ELSE transaction_sender END)
                    IS NOT DISTINCT FROM
                    (CASE WHEN folds_case THEN lower(signer_main_address)
                          ELSE signer_main_address END);
            END IF;

            -- A Tron success that moved nothing failed: its fee posts beside a failed payout.
            transaction_succeeded := public.withdrawal_transaction_outcome(NEW.withdrawal_id, withdrawal_transaction_id);
            IF NOT sender_proved OR
               transaction_succeeded IS NULL OR
               NOT (
                   (withdrawal_status = 'confirmed' AND transaction_succeeded = TRUE) OR
                   (withdrawal_status = 'failed' AND transaction_succeeded = FALSE AND
                    withdrawal_failure_code = 'protocol_execution_failed')
               ) THEN
                RAISE EXCEPTION 'fee settlement requires a bound-signer confirmed or protocol-failed receipt'
                    USING ERRCODE = '23514';
            END IF;
            SELECT asset.decimals
              INTO native_decimals
              FROM chain_assets asset
             WHERE asset.id = NEW.chain_asset_id
               AND asset.blockchain_id = NEW.blockchain_id
               AND asset.standard = 'native'
               AND asset.amount_model = 'atomic_integer';
            IF NOT FOUND THEN
                RAISE EXCEPTION 'withdrawal network-fee settlement must use the network native asset'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_fee IS NULL OR transaction_fee <= 0 OR
               NEW.amount IS DISTINCT FROM transaction_fee THEN
                RAISE EXCEPTION 'withdrawal network-fee posting must equal the linked confirmed transaction fee'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_raw_fee IS NULL OR length(transaction_raw_fee) > 78 OR
               transaction_raw_fee !~ '^(0|[1-9][0-9]*)$' THEN
                RAISE EXCEPTION 'linked transaction fee raw/display values are inconsistent'
                    USING ERRCODE = '23514';
            END IF;
            IF transaction_raw_fee::numeric IS DISTINCT FROM
               transaction_fee * power(10::numeric, native_decimals) THEN
                RAISE EXCEPTION 'linked transaction fee raw/display values are inconsistent'
                    USING ERRCODE = '23514';
            END IF;
            IF fee_event_kind IS NOT NULL AND NOT EXISTS (
                SELECT 1
                  FROM chain_events event
                  JOIN chain_effects effect
                    ON effect.event_id = event.id
                   AND effect.blockchain_id = event.blockchain_id
                 WHERE event.chain_transaction_id = withdrawal_transaction_id
                   AND event.blockchain_id = NEW.blockchain_id
                   AND event.status = 'canonical'
                   AND event.finality IN ('confirmed', 'finalized')
                   AND event.event_kind = fee_event_kind
                   AND effect.chain_asset_id = NEW.chain_asset_id
                   AND effect.kind = 'fee'
                   AND (CASE WHEN folds_case THEN lower(effect.address) ELSE effect.address END)
                       = (CASE WHEN folds_case THEN lower(signer_main_address)
                               ELSE signer_main_address END)
                   AND effect.amount = -transaction_fee
                   AND effect.raw_amount = '-' || transaction_raw_fee
            ) THEN
                RAISE EXCEPTION 'fee settlement requires the exact canonical signer fee effect'
                    USING ERRCODE = '23514';
            END IF;
        ELSIF NEW.role = 'rent' THEN
            expected_purpose := 'account_rent';
            IF withdrawal_status <> 'confirmed' OR
               transaction_succeeded IS DISTINCT FROM TRUE THEN
                RAISE EXCEPTION 'rent settlement requires a confirmed successful withdrawal'
                    USING ERRCODE = '23514';
            END IF;
            SELECT asset.decimals
              INTO native_decimals
              FROM chain_assets asset
             WHERE asset.id = NEW.chain_asset_id
               AND asset.blockchain_id = NEW.blockchain_id
               AND asset.standard = 'native'
               AND asset.amount_model = 'atomic_integer';
            IF NOT FOUND THEN
                RAISE EXCEPTION 'withdrawal rent settlement must use the network native asset'
                    USING ERRCODE = '23514';
            END IF;
            -- The intent this system signed must have funded the account (where a restore lost it, a recovery's match
            -- of the payout to this transfer), and the landed transaction must have paid what it posts: none where
            -- CreateIdempotent found the account open, the rest where an outsider funded its address first, more where
            -- the Rent sysvar rose; the consumed hold below bounds it.
            IF NOT EXISTS (
                SELECT 1
                  FROM public.solana_transaction_intents AS funded
                  JOIN public.signed_transaction_intents AS signed_intent
                    ON signed_intent.id = funded.signed_transaction_intent_id
                  JOIN public.chain_transactions AS landed
                    ON landed.id = withdrawal_transaction_id
                   AND landed.blockchain_id = signed_intent.blockchain_id
                   AND landed.tx_hash = signed_intent.tx_hash
                 WHERE funded.withdrawal_id = NEW.withdrawal_id
                   AND funded.blockchain_id = NEW.blockchain_id
                   AND funded.rent_lamports > 0
            ) AND NOT EXISTS (
                SELECT 1
                  FROM public.recovery_outflow_decisions AS decision
                 WHERE decision.withdrawal_id = NEW.withdrawal_id
                   AND decision.chain_transaction_id = withdrawal_transaction_id
                   AND decision.decision = 'payout'
            ) THEN
                RAISE EXCEPTION 'rent settlement requires the landed intent that funded the account'
                    USING ERRCODE = '23514';
            END IF;
            IF public.withdrawal_rent_charged(NEW.withdrawal_id, withdrawal_transaction_id)
               IS DISTINCT FROM NEW.amount THEN
                RAISE EXCEPTION 'rent settlement requires the landed transaction to have paid the rent'
                    USING ERRCODE = '23514';
            END IF;
        ELSE
            RAISE EXCEPTION 'unsupported withdrawal settlement posting role %', NEW.role
                USING ERRCODE = '23514';
        END IF;

        IF NOT EXISTS (
            SELECT 1
              FROM withdrawal_reservations reservation
             WHERE reservation.settlement_posting_id = NEW.id
               AND reservation.status = 'consumed'
               AND reservation.withdrawal_id = NEW.withdrawal_id
               AND reservation.project_asset_account_id = NEW.project_asset_account_id
               AND reservation.blockchain_id = NEW.blockchain_id
               AND reservation.chain_asset_id = NEW.chain_asset_id
               AND reservation.purpose = expected_purpose
               AND (
                   (expected_purpose = 'principal' AND reservation.amount = NEW.amount) OR
                   (expected_purpose = 'network_fee' AND (reservation.amount >= NEW.amount OR EXISTS (
                       SELECT 1
                         FROM public.treasury_incidents AS incident
                        WHERE incident.chain_transaction_id = withdrawal_transaction_id
                          AND incident.blockchain_id = NEW.blockchain_id
                          AND incident.chain_asset_id = NEW.chain_asset_id
                          AND incident.kind = 'fee_hold_overrun'
                          AND incident.amount = reservation.amount - NEW.amount))) OR
                   -- Rent posts what the landed transaction charged: the hold, less only where the hold names
                   -- that the rest went unspent, more only beside the incident naming the overrun.
                   (expected_purpose = 'account_rent' AND (
                       (reservation.amount = NEW.amount AND reservation.release_reason_code IS NULL) OR
                       (reservation.amount > NEW.amount AND
                        reservation.release_reason_code = 'rent_partially_charged') OR
                       (reservation.amount < NEW.amount AND reservation.release_reason_code IS NULL AND EXISTS (
                           SELECT 1
                             FROM public.treasury_incidents AS incident
                            WHERE incident.chain_transaction_id = withdrawal_transaction_id
                              AND incident.blockchain_id = NEW.blockchain_id
                              AND incident.chain_asset_id = NEW.chain_asset_id
                              AND incident.kind = 'rent_hold_overrun'
                              AND incident.amount = reservation.amount - NEW.amount))))
               )
        ) THEN
            RAISE EXCEPTION 'withdrawal settlement posting requires one matching consumed reservation'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'operator_adjustment' THEN
        PERFORM 1
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'operator adjustment requires an audit event'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'reversal' THEN
        SELECT original.amount,
               CASE WHEN original.direction = 'credit' THEN 'debit' ELSE 'credit' END
          INTO referenced_amount, referenced_direction
          FROM project_asset_postings original
         WHERE original.id = NEW.reverses_posting_id
           AND original.project_asset_account_id = NEW.project_asset_account_id;
        PERFORM 1
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND OR referenced_amount IS NULL OR referenced_amount IS DISTINCT FROM NEW.amount OR
           referenced_direction IS DISTINCT FROM NEW.direction THEN
            RAISE EXCEPTION 'reversal must exactly invert one posting and have audit provenance'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported project asset posting source %', NEW.source_type
            USING ERRCODE = '23514';
    END CASE;
    RETURN NEW;
END;
$function$;

CREATE TRIGGER solana_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.solana_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('Solana transaction intents are immutable');
CREATE TRIGGER solana_transaction_intents_validate BEFORE INSERT ON public.solana_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_solana_transaction_intent();
CREATE TRIGGER tron_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.tron_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('Tron transaction intents are immutable');
CREATE TRIGGER tron_transaction_intents_insert_guard BEFORE INSERT ON public.tron_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_tron_transaction_intent();
CREATE TRIGGER xrpl_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.xrpl_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('XRPL transaction intents are immutable');
CREATE TRIGGER xrpl_transaction_intents_validate BEFORE INSERT ON public.xrpl_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_xrpl_transaction_intent();
GRANT SELECT,INSERT ON TABLE public.solana_transaction_intents TO fiatless_runtime;
GRANT SELECT,INSERT ON TABLE public.tron_transaction_intents TO fiatless_runtime;
GRANT SELECT,INSERT ON TABLE public.xrpl_transaction_intents TO fiatless_runtime;
REVOKE UPDATE (created_at) ON public.signed_transaction_intents FROM fiatless_runtime;
GRANT UPDATE, DELETE ON public.signed_transaction_intents TO fiatless_runtime;

COMMIT;
