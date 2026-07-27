BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 32 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 32 — Tron outbound signed intents.
--
-- The durable outbound skeleton is already chain-neutral: withdrawals,
-- reservations, signed_transaction_intents (protocol-discriminated, and the
-- nonce column is already required to be NULL for non-EVM protocols) and
-- outbound_broadcast_attempts all apply unchanged. What Tron needs is the one
-- thing it does differently from EVM, and it is the thing that makes a send
-- safe.
--
-- EVM prevents a double spend with a nonce: two transactions from one account
-- with the same nonce cannot both be included, so an ambiguous broadcast is
-- resolved by reading the account's nonce state. Tron has no nonce. Its replay
-- protection is a reference block plus an expiration timestamp baked into the
-- signed bytes, and its transaction id is the hash of those bytes.
--
-- That difference cuts both ways:
--
--   * Worse: two signings of the same withdrawal produce two different, both
--     individually valid transactions. Nothing on chain stops both from being
--     included. The database must be what stops a second signing.
--
--   * Better: once expiration passes, a Tron transaction can never be included
--     by any node, ever. That is a definitive proof of no-send that EVM has to
--     reconstruct from nonce state and node agreement.
--
-- This table records the exact signed parameters so both properties are
-- enforceable: the expiration is durable and queryable, and a second signing is
-- refused while the previous one could still land.

CREATE TABLE public.tron_transaction_intents (
    signed_transaction_intent_id UUID PRIMARY KEY,
    withdrawal_id UUID NOT NULL,
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,
    -- The reference block the signed bytes commit to. Tron rejects a
    -- transaction whose reference block is not on the node's chain, so this is
    -- also what binds a send to a specific fork.
    ref_block_number BIGINT NOT NULL CHECK (ref_block_number >= 0),
    ref_block_bytes BYTEA NOT NULL CHECK (octet_length(ref_block_bytes) = 2),
    ref_block_hash BYTEA NOT NULL CHECK (octet_length(ref_block_hash) = 8),
    -- Both are inside the signed bytes; neither can be adjusted after signing.
    transaction_timestamp TIMESTAMPTZ(6) NOT NULL,
    expiration TIMESTAMPTZ(6) NOT NULL,
    -- Energy ceiling for a TRC-20 call, in SUN. Zero for a plain TRX transfer,
    -- which spends bandwidth rather than energy.
    fee_limit_sun BIGINT NOT NULL CHECK (fee_limit_sun >= 0),
    source_address TEXT NOT NULL CHECK (source_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'),
    destination_address TEXT NOT NULL CHECK (
        destination_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$' AND
        destination_address <> source_address
    ),
    -- NULL for a native TRX transfer; the TRC-20 contract otherwise.
    contract_address TEXT CHECK (
        contract_address IS NULL OR
        (contract_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$' AND
         contract_address <> source_address)
    ),
    amount_sun NUMERIC NOT NULL CHECK (
        amount_sun > 0 AND amount_sun = trunc(amount_sun) AND
        amount_sun::text NOT IN ('NaN', 'Infinity', '-Infinity')
    ),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_tron_transaction_intents_identity
        UNIQUE (signed_transaction_intent_id, withdrawal_id, blockchain_id),
    CONSTRAINT fk_tron_transaction_intents_intent
        FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id)
        REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id)
        ON DELETE RESTRICT,
    -- Tron's own ceiling. A longer window would leave a signed transaction
    -- spendable for longer than the protocol permits and would make the
    -- no-send proof below unreachable in practice.
    CONSTRAINT ck_tron_transaction_intents_window CHECK (
        expiration > transaction_timestamp AND
        expiration <= transaction_timestamp + INTERVAL '24 hours'
    ),
    CHECK (transaction_timestamp >= created_at - INTERVAL '10 minutes')
);

CREATE INDEX idx_tron_transaction_intents_withdrawal
    ON public.tron_transaction_intents (withdrawal_id, expiration DESC);
-- Recovery scans for intents whose window has closed.
CREATE INDEX idx_tron_transaction_intents_expiration
    ON public.tron_transaction_intents (expiration, signed_transaction_intent_id);

-- Signed parameters are the transaction. Editing any of them would describe a
-- different transaction than the bytes that were signed and possibly sent.
CREATE FUNCTION public.reject_tron_transaction_intent_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    RAISE EXCEPTION 'Tron transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER tron_transaction_intents_immutable
BEFORE UPDATE OR DELETE ON public.tron_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.reject_tron_transaction_intent_mutation();

-- This guard is Tron's replacement for the EVM nonce guarantee. Without a
-- nonce, nothing on chain prevents two separately signed transactions for the
-- same withdrawal from both being included, so the refusal has to live here.
CREATE FUNCTION public.validate_new_tron_transaction_intent()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_project UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    withdrawal_asset UUID;
    asset_standard TEXT;
    asset_contract TEXT;
    live_intent UUID;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.project_id,
           intent.blockchain_id, intent.chain_asset_id
      INTO intent_protocol, intent_withdrawal, intent_project,
           intent_blockchain, intent_asset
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
       intent_project IS DISTINCT FROM NEW.project_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Tron transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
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
$$;

CREATE TRIGGER tron_transaction_intents_insert_guard
BEFORE INSERT ON public.tron_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_tron_transaction_intent();

GRANT SELECT, INSERT ON TABLE public.tron_transaction_intents TO fiatless_runtime;

COMMENT ON TABLE public.tron_transaction_intents IS
    'Immutable signed parameters of one Tron outbound transaction. The expiration is the durable proof that a transaction can no longer be included, which is what replaces the EVM nonce for resolving an ambiguous send.';

COMMIT;
