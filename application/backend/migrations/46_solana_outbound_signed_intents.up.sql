BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $migration$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 46 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$migration$;

-- Migration 46 — Solana outbound signed intents.
--
-- The durable outbound skeleton already names this chain: signed_transaction_intents
-- has admitted 'solana' since migration 8, and migration 45 removed the EVM-only
-- settlement gate. What Solana needs is the sidecar recording what makes a send
-- safe, and its shape is Tron's rather than EVM's.
--
-- # Where Solana sits among the five
--
--   EVM      A nonce. Re-signing at it is safe; proving a non-send means
--            reconstructing it from account state.
--   XRPL     A sequence AND a ledger expiry — both halves.
--   Bitcoin  The outpoint is the nonce, chain-enforced, but nothing expires.
--   Tron     No nonce; nothing on chain stops two signings from both landing, so
--            the DATABASE must refuse the second. In exchange, an expiration
--            makes non-inclusion definitively provable.
--   Solana   TRON'S SHAPE. A transaction commits to a recentBlockhash, and the
--            cluster rejects it once that blockhash ages out — roughly 150 slots,
--            about a minute. There is no nonce, so two signings with different
--            blockhashes are two independently includable transactions and only
--            this table can refuse the second.
--
-- (Solana does offer durable nonce accounts, which would give it EVM's property
-- as well. That is deliberately out of scope: a nonce account is a separate
-- on-chain account to create, fund and advance, and it is not needed to make the
-- lane safe — the expiry already is.)
--
-- # Why the expiry is a BLOCK HEIGHT and not a timestamp
--
-- Solana's own expiry rule is expressed as lastValidBlockHeight, returned with
-- the blockhash. Storing a clock time instead would mean converting through an
-- assumed slot rate, and a cluster that slows down would make this system believe
-- a transaction was dead while validators would still accept it. A height cannot
-- drift.

CREATE TABLE public.solana_transaction_intents (
    signed_transaction_intent_id UUID PRIMARY KEY,
    withdrawal_id UUID NOT NULL,
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,

    -- The blockhash the signature commits to. base58, 32 bytes, CASE SIGNIFICANT
    -- — which is why nothing here folds it.
    recent_blockhash TEXT NOT NULL CHECK (
        recent_blockhash ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'
    ),
    -- The expiry. Once the cluster's block height passes this, the blockhash has
    -- aged out and no validator will accept the transaction, ever.
    last_valid_block_height BIGINT NOT NULL CHECK (last_valid_block_height > 0),
    -- The height observed when the blockhash was taken. Recorded so the window's
    -- size is auditable rather than inferred.
    signed_at_block_height BIGINT NOT NULL CHECK (signed_at_block_height > 0),

    -- Pubkeys are base58 and case significant.
    source_address TEXT NOT NULL CHECK (source_address ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'),
    destination_address TEXT NOT NULL CHECK (
        destination_address ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$' AND
        destination_address <> source_address
    ),

    -- Lamports: 1 SOL is 1_000_000_000. The ceiling is well above the total
    -- supply, which no payment can approach.
    amount_lamports BIGINT NOT NULL CHECK (
        amount_lamports > 0 AND amount_lamports <= 1000000000000000000
    ),
    fee_lamports BIGINT NOT NULL CHECK (fee_lamports > 0 AND fee_lamports <= 1000000000),

    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,

    -- The window must be forward-looking and no longer than the protocol's own.
    -- Solana expires a blockhash after 150 blocks; a stored window beyond that
    -- would claim a transaction is still live when the cluster has already
    -- rejected it, which turns a provable non-send back into a guess.
    CONSTRAINT ck_solana_transaction_intents_window CHECK (
        last_valid_block_height > signed_at_block_height AND
        last_valid_block_height <= signed_at_block_height + 150
    ),
    CONSTRAINT uq_solana_transaction_intents_identity
        UNIQUE (signed_transaction_intent_id, withdrawal_id, blockchain_id),
    CONSTRAINT fk_solana_transaction_intents_intent
        FOREIGN KEY (signed_transaction_intent_id, withdrawal_id, blockchain_id)
        REFERENCES public.signed_transaction_intents(id, withdrawal_id, blockchain_id)
        ON DELETE RESTRICT
);

CREATE INDEX idx_solana_transaction_intents_withdrawal
    ON public.solana_transaction_intents (withdrawal_id, last_valid_block_height DESC);
CREATE INDEX idx_solana_transaction_intents_expiry
    ON public.solana_transaction_intents (last_valid_block_height, signed_transaction_intent_id);

CREATE FUNCTION public.reject_solana_transaction_intent_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    RAISE EXCEPTION 'Solana transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER solana_transaction_intents_immutable
BEFORE UPDATE OR DELETE ON public.solana_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.reject_solana_transaction_intent_mutation();

-- ── The single-send rule ───────────────────────────────────────────────────

CREATE FUNCTION public.validate_new_solana_transaction_intent()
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
        RAISE EXCEPTION 'Solana transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'solana' THEN
        RAISE EXCEPTION 'Solana transaction intent must describe a solana protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_project IS DISTINCT FROM NEW.project_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Solana transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;

    -- SPL tokens are decoded by the canonical runtime, but a token WITHDRAWAL
    -- needs more than a decoder: an associated token account for the destination,
    -- created and rent-funded, or the transfer fails. Native SOL only until that
    -- path exists — signing a token transfer that cannot land would consume the
    -- blockhash window for nothing.
    SELECT withdrawal.chain_asset_id INTO withdrawal_asset
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'Solana transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard INTO asset_standard
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Solana transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;
    IF asset_standard <> 'native' THEN
        RAISE EXCEPTION 'Solana withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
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
       AND previous.last_valid_block_height >= NEW.signed_at_block_height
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
$$;

CREATE TRIGGER solana_transaction_intents_validate
BEFORE INSERT ON public.solana_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_solana_transaction_intent();

GRANT SELECT, INSERT ON public.solana_transaction_intents TO fiatless_runtime;

-- NO fiatless_admin grant. AdminForth surfaces no Solana intent resource, and
-- TestDatabaseRoleBoundaryMatchesAdminForthResources asserts the admin role reads
-- exactly what AdminForth exposes.

COMMIT;
