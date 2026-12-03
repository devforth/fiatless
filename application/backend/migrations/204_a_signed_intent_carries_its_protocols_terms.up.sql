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

-- What a Tron, XRPL or Solana signature says to its chain's replay rules moves from a row of its own onto the intent, on
-- its protocol's rows alone. Each validator moves with its refusals, but for the arms that matched the two rows.
LOCK TABLE public.signed_transaction_intents, public.tron_transaction_intents, public.xrpl_transaction_intents,
           public.solana_transaction_intents IN ACCESS EXCLUSIVE MODE;

ALTER TABLE public.signed_transaction_intents
    ADD COLUMN tron_expiration timestamp(6) with time zone,
    ADD COLUMN tron_contract_address text,
    ADD COLUMN xrpl_account_sequence bigint,
    ADD COLUMN xrpl_last_ledger_sequence bigint,
    ADD COLUMN xrpl_source_address text,
    ADD COLUMN xrpl_destination_address text,
    ADD COLUMN xrpl_amount_drops bigint,
    ADD COLUMN xrpl_fee_drops bigint,
    ADD COLUMN xrpl_issued_currency text,
    ADD COLUMN xrpl_issued_issuer text,
    ADD COLUMN xrpl_issued_value numeric,
    ADD COLUMN solana_last_valid_block_height bigint,
    ADD COLUMN solana_signed_at_block_height bigint,
    ADD COLUMN solana_token_mint text,
    ADD COLUMN solana_rent_lamports bigint,
    ADD COLUMN solana_fee_payer_address text;
COMMENT ON COLUMN public.signed_transaction_intents.tron_expiration IS 'The durable proof that a Tron transaction can no longer be included, which is what replaces the EVM nonce for resolving an ambiguous send.';
COMMENT ON COLUMN public.signed_transaction_intents.xrpl_issued_value IS 'The exact decimal value signed into the Payment Amount object. NUMERIC without a typmod: an issued amount has no fixed scale.';

ALTER TABLE public.signed_transaction_intents DISABLE TRIGGER USER;
UPDATE public.signed_transaction_intents AS intent
   SET tron_expiration = terms.expiration,
       tron_contract_address = terms.contract_address
  FROM public.tron_transaction_intents AS terms
 WHERE terms.signed_transaction_intent_id = intent.id;
UPDATE public.signed_transaction_intents AS intent
   SET xrpl_account_sequence = terms.account_sequence,
       xrpl_last_ledger_sequence = terms.last_ledger_sequence,
       xrpl_source_address = terms.source_address,
       xrpl_destination_address = terms.destination_address,
       xrpl_amount_drops = terms.amount_drops,
       xrpl_fee_drops = terms.fee_drops,
       xrpl_issued_currency = terms.issued_currency,
       xrpl_issued_issuer = terms.issued_issuer,
       xrpl_issued_value = terms.issued_value
  FROM public.xrpl_transaction_intents AS terms
 WHERE terms.signed_transaction_intent_id = intent.id;
UPDATE public.signed_transaction_intents AS intent
   SET solana_last_valid_block_height = terms.last_valid_block_height,
       solana_signed_at_block_height = terms.signed_at_block_height,
       solana_token_mint = terms.token_mint,
       solana_rent_lamports = terms.rent_lamports,
       solana_fee_payer_address = terms.fee_payer_address
  FROM public.solana_transaction_intents AS terms
 WHERE terms.signed_transaction_intent_id = intent.id;
ALTER TABLE public.signed_transaction_intents ENABLE TRIGGER USER;
DROP TABLE public.solana_transaction_intents;
DROP TABLE public.tron_transaction_intents;
DROP TABLE public.xrpl_transaction_intents;

-- Each protocol's hash as its scanner spells it (pkg/chainhash): the single-send and absence rules join the two by it.
ALTER TABLE public.signed_transaction_intents
    DROP CONSTRAINT signed_transaction_intents_tx_hash_check,
    ADD CONSTRAINT signed_transaction_intents_tx_hash_check CHECK (
        CASE protocol WHEN 'evm' THEN tx_hash ~ '^0x[0-9a-f]{64}$'
                      WHEN 'tron' THEN tx_hash ~ '^[0-9a-f]{64}$'
                      WHEN 'bitcoin' THEN tx_hash ~ '^[0-9a-f]{64}$'
                      WHEN 'xrpl' THEN tx_hash ~ '^[0-9A-F]{64}$'
                      WHEN 'solana' THEN tx_hash ~ '^[1-9A-HJ-NP-Za-km-z]{86,88}$'
                      ELSE FALSE END),
    ADD CONSTRAINT ck_signed_transaction_intents_tron CHECK (
        CASE WHEN protocol = 'tron' THEN tron_expiration IS NOT NULL
             ELSE (tron_expiration, tron_contract_address) IS NULL END),
    ADD CONSTRAINT tron_transaction_intents_contract_address_check CHECK (
        tron_contract_address IS NULL OR tron_contract_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$'),
    ADD CONSTRAINT ck_signed_transaction_intents_xrpl CHECK (
        CASE WHEN protocol = 'xrpl' THEN (xrpl_account_sequence, xrpl_last_ledger_sequence, xrpl_source_address,
                                          xrpl_destination_address, xrpl_fee_drops) IS NOT NULL
             ELSE (xrpl_account_sequence, xrpl_last_ledger_sequence, xrpl_source_address, xrpl_destination_address,
                   xrpl_amount_drops, xrpl_fee_drops, xrpl_issued_currency, xrpl_issued_issuer, xrpl_issued_value) IS NULL END),
    ADD CONSTRAINT ck_xrpl_transaction_intents_one_amount CHECK (
        protocol <> 'xrpl'
        OR (xrpl_amount_drops IS NOT NULL AND (xrpl_issued_currency, xrpl_issued_issuer, xrpl_issued_value) IS NULL)
        OR (xrpl_amount_drops IS NULL AND (xrpl_issued_currency, xrpl_issued_issuer, xrpl_issued_value) IS NOT NULL)),
    ADD CONSTRAINT ck_xrpl_transaction_intents_issued_currency CHECK (
        xrpl_issued_currency IS NULL OR (xrpl_issued_currency <> 'XRP' AND
                                         (length(xrpl_issued_currency) = 3 OR xrpl_issued_currency ~ '^[0-9A-F]{40}$'))),
    ADD CONSTRAINT ck_xrpl_transaction_intents_issued_issuer CHECK (
        xrpl_issued_issuer IS NULL OR xrpl_issued_issuer ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'),
    ADD CONSTRAINT ck_xrpl_transaction_intents_issued_value CHECK (
        xrpl_issued_value IS NULL OR
        (xrpl_issued_value > 0 AND xrpl_issued_value::text <> ALL (ARRAY['NaN', 'Infinity', '-Infinity']))),
    ADD CONSTRAINT xrpl_transaction_intents_account_sequence_check CHECK (
        xrpl_account_sequence > 0 AND xrpl_account_sequence <= 4294967295),
    ADD CONSTRAINT xrpl_transaction_intents_last_ledger_sequence_check CHECK (
        xrpl_last_ledger_sequence > 0 AND xrpl_last_ledger_sequence <= 4294967295),
    ADD CONSTRAINT xrpl_transaction_intents_amount_drops_check CHECK (
        xrpl_amount_drops > 0 AND xrpl_amount_drops <= 100000000000000000),
    ADD CONSTRAINT xrpl_transaction_intents_fee_drops_check CHECK (
        xrpl_fee_drops > 0 AND xrpl_fee_drops <= 1000000000),
    ADD CONSTRAINT xrpl_transaction_intents_source_address_check CHECK (
        xrpl_source_address IS NULL OR xrpl_source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'),
    ADD CONSTRAINT xrpl_transaction_intents_check CHECK (
        xrpl_destination_address IS NULL OR
        (xrpl_destination_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$' AND xrpl_destination_address <> xrpl_source_address)),
    ADD CONSTRAINT ck_signed_transaction_intents_solana CHECK (
        CASE WHEN protocol = 'solana' THEN (solana_last_valid_block_height, solana_signed_at_block_height,
                                            solana_rent_lamports) IS NOT NULL
             ELSE (solana_last_valid_block_height, solana_signed_at_block_height, solana_token_mint, solana_rent_lamports,
                   solana_fee_payer_address) IS NULL END),
    ADD CONSTRAINT ck_solana_transaction_intents_asset_shape CHECK (
        solana_token_mint IS NOT NULL OR COALESCE(solana_rent_lamports, 0) = 0),
    ADD CONSTRAINT ck_solana_transaction_intents_window CHECK (
        solana_last_valid_block_height > solana_signed_at_block_height AND
        solana_last_valid_block_height <= solana_signed_at_block_height + 150),
    ADD CONSTRAINT solana_transaction_intents_last_valid_block_height_check CHECK (solana_last_valid_block_height > 0),
    ADD CONSTRAINT solana_transaction_intents_signed_at_block_height_check CHECK (solana_signed_at_block_height > 0),
    ADD CONSTRAINT solana_transaction_intents_rent_lamports_check CHECK (
        solana_rent_lamports >= 0 AND solana_rent_lamports <= 100000000),
    ADD CONSTRAINT solana_transaction_intents_token_mint_check CHECK (
        solana_token_mint IS NULL OR solana_token_mint ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$');

-- The sequences other payouts hold on an XRPL account; every other read starts from the payout.
CREATE INDEX idx_xrpl_transaction_intents_sequence ON public.signed_transaction_intents
    USING btree (blockchain_id, xrpl_source_address, xrpl_account_sequence) WHERE xrpl_account_sequence IS NOT NULL;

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
    asset_standard TEXT;
    asset_contract TEXT;
    live_intent UUID;
BEGIN
    -- Tron takes an expiration at most a day past the transaction's time, which is its signing time.
    IF NEW.tron_expiration > NEW.signed_at + interval '24 hours' THEN
        RAISE EXCEPTION 'a Tron intent expires at most a day after it was signed'
            USING ERRCODE = '23514', CONSTRAINT = 'tron_intent_expires_within_a_day';
    END IF;

    -- A native transfer carries no contract; a token transfer must name the
    -- exact contract of the withdrawal's own asset. Sending a different token
    -- than the one reserved would move value the ledger never held.
    SELECT asset.standard, asset.identity ->> 'contract_address'
      INTO asset_standard, asset_contract
      FROM public.chain_assets AS asset
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;
    IF asset_standard = 'native' THEN
        IF NEW.tron_contract_address IS NOT NULL THEN
            RAISE EXCEPTION 'native Tron transfer must not name a contract'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'tron_trc20' THEN
        IF NEW.tron_contract_address IS DISTINCT FROM asset_contract THEN
            RAISE EXCEPTION 'Tron token transfer must name its own asset contract'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'Tron withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- The single-send rule, and the reason these columns exist. A previous intent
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
    SELECT previous.id
      INTO live_intent
      FROM public.signed_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND (
           previous.tron_expiration > clock_timestamp() OR
           EXISTS (
               SELECT 1
                 FROM public.outbound_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id = previous.id
                  AND attempt.status = 'started'
           ) OR
           EXISTS (
               SELECT 1
                 FROM public.chain_transactions AS landed
                WHERE landed.blockchain_id = previous.blockchain_id
                  AND landed.tx_hash = previous.tx_hash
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
    SELECT withdrawal.amount,
           asset.standard,
           asset.identity ->> 'currency',
           asset.identity ->> 'issuer'
      INTO withdrawal_amount, asset_standard, asset_currency, asset_issuer
      FROM public.withdrawals AS withdrawal
      JOIN public.chain_assets AS asset ON asset.id = withdrawal.chain_asset_id
     WHERE withdrawal.id = NEW.withdrawal_id;

    IF asset_standard = 'native' THEN
        IF NEW.xrpl_amount_drops IS NULL THEN
            RAISE EXCEPTION 'a native XRPL intent must carry a drops amount'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'xrpl_issued' THEN
        IF NEW.xrpl_issued_value IS NULL THEN
            RAISE EXCEPTION 'an XRPL issued-currency intent must carry an issued amount'
                USING ERRCODE = '23514';
        END IF;
        -- The signed Amount object must name the asset the withdrawal is FOR.
        -- Two issuers' 'USD' are different money; a signature naming the wrong
        -- one would pay the customer in an asset nobody owes them, out of a
        -- balance this deployment never held.
        IF NEW.xrpl_issued_currency IS DISTINCT FROM asset_currency OR
           NEW.xrpl_issued_issuer IS DISTINCT FROM asset_issuer THEN
            RAISE EXCEPTION
                'XRPL issued intent signs %/% but the withdrawal is for %/%',
                NEW.xrpl_issued_currency, NEW.xrpl_issued_issuer, asset_currency, asset_issuer
                USING ERRCODE = '23514';
        END IF;
        IF NEW.xrpl_issued_value IS DISTINCT FROM withdrawal_amount THEN
            RAISE EXCEPTION
                'XRPL issued intent signs % but the withdrawal is for %',
                NEW.xrpl_issued_value, withdrawal_amount
                USING ERRCODE = '23514';
        END IF;

        -- Each refusal by name. An operator who has to provision a trust line
        -- has a different job from one who has to get authorized or raise a
        -- limit, and a single 'cannot pay' would tell them none of it.
        source_refusal := public.xrpl_trust_line_refusal(
            NEW.blockchain_id, NEW.xrpl_source_address, NEW.chain_asset_id,
            NEW.xrpl_issued_value, 'send');
        IF source_refusal IS NOT NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % %',
                NEW.xrpl_source_address, source_refusal
                USING ERRCODE = '55000';
        END IF;
        destination_refusal := public.xrpl_trust_line_refusal(
            NEW.blockchain_id, NEW.xrpl_destination_address, NEW.chain_asset_id,
            NEW.xrpl_issued_value, 'receive');
        IF destination_refusal IS NOT NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: destination % %',
                NEW.xrpl_destination_address, destination_refusal
                USING ERRCODE = '55000';
        END IF;

        -- The fee is XRP even when the payment is not, and it must come from
        -- OUTSIDE the account's reserve. An account whose whole balance is
        -- reserve holds a full IOU balance it cannot move at all.
        spendable := public.xrpl_account_spendable_drops(
            NEW.blockchain_id, NEW.xrpl_source_address);
        IF spendable IS NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % has no observed XRP reserve state',
                NEW.xrpl_source_address
                USING ERRCODE = '55000';
        END IF;
        IF spendable < NEW.xrpl_fee_drops THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % has % spendable drops and the fee is %',
                NEW.xrpl_source_address, spendable, NEW.xrpl_fee_drops
                USING ERRCODE = '55000';
        END IF;
    ELSE
        RAISE EXCEPTION 'XRPL withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- THE SINGLE-SEND RULE, per signing: each at another sequence must be past its window, and none may have landed.
    SELECT previous.id, previous.xrpl_account_sequence
      INTO conflicting_intent, conflicting_sequence
      FROM public.signed_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.xrpl_account_sequence IS DISTINCT FROM NEW.xrpl_account_sequence
       AND (NOT EXISTS (
                SELECT 1
                  FROM public.chain_sync_checkpoints AS checkpoint
                 WHERE checkpoint.blockchain_id = previous.blockchain_id
                   AND checkpoint.stream = 'live:xrpl:canonical:v1'
                   AND checkpoint.halted_at IS NULL
                   AND checkpoint.scanner_stale IS FALSE
                   AND checkpoint.last_error IS NULL
                   -- One past the last ledger: the scanner may still rewind that one.
                   AND checkpoint.next_position > previous.xrpl_last_ledger_sequence + 1)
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
    asset_standard TEXT;
    asset_mint TEXT;
    live_intent UUID;
BEGIN
    SELECT asset.standard, asset.identity ->> 'mint'
      INTO asset_standard, asset_mint
      FROM public.chain_assets AS asset
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;

    -- The asset decides the shape, and the shape is not the signer's to choose.
    -- A native withdrawal signed as a token transfer would move a token the
    -- ledger is holding SOL against, and the reverse moves SOL against a token
    -- hold. Both settle, and both settle the wrong account.
    IF asset_standard = 'native' THEN
        IF NEW.solana_token_mint IS NOT NULL THEN
            RAISE EXCEPTION 'a native Solana intent names no mint'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'solana_spl' THEN
        IF NEW.solana_token_mint IS NULL THEN
            RAISE EXCEPTION 'an SPL Solana intent must carry its mint'
                USING ERRCODE = '23514';
        END IF;
        -- Compared EXACTLY. A mint is base58 and case significant, and the
        -- allowlisted identity is the only spelling the decoder will ever match,
        -- so an intent naming a different one describes a transfer this system
        -- would never see land.
        IF asset_mint IS NULL OR NEW.solana_token_mint <> asset_mint THEN
            RAISE EXCEPTION
                'Solana intent mint % is not the withdrawal asset''s mint', NEW.solana_token_mint
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'Solana withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- The treasury pays the fee of every Solana send of ours, a sweep's too.
    IF NOT EXISTS (
        SELECT 1 FROM public.chain_signer_bindings AS signer
         WHERE signer.blockchain_id = NEW.blockchain_id AND signer.main_address = NEW.solana_fee_payer_address) THEN
        RAISE EXCEPTION 'a Solana intent''s fee payer is its network''s treasury, not %',
            NEW.solana_fee_payer_address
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
    -- last valid block height, its blockhash has aged out and no validator will
    -- ever accept it again, so re-signing is the only thing that can move the
    -- withdrawal — refusing after that would strand it forever.
    SELECT previous.id
      INTO live_intent
      FROM public.signed_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       -- Past the expiry by the 32 blocks the scanner may rewind, as the absence proof waits (version 146).
       AND previous.solana_last_valid_block_height + 32 >= NEW.solana_signed_at_block_height
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % whose blockhash is still valid; wait for block height %',
            NEW.withdrawal_id, live_intent, NEW.solana_signed_at_block_height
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
                 FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND intent.protocol = 'tron'
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND intent.protocol = 'tron'
                  AND NOT public.tron_chain_time_has_passed(intent.blockchain_id, intent.tron_expiration)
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
                 FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND intent.protocol = 'xrpl'
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND intent.protocol = 'xrpl'
                  AND NOT EXISTS (
                          SELECT 1
                            FROM public.chain_sync_checkpoints AS checkpoint
                           WHERE checkpoint.blockchain_id = intent.blockchain_id
                             AND checkpoint.stream = 'live:xrpl:canonical:v1'
                             AND checkpoint.halted_at IS NULL
                             AND checkpoint.scanner_stale IS FALSE
                             AND checkpoint.last_error IS NULL
                             -- One past the last ledger: the scanner may still rewind that one.
                             AND checkpoint.next_position > intent.xrpl_last_ledger_sequence + 1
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
                 FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND intent.protocol = 'solana'
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND intent.protocol = 'solana'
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
                             AND (block.metadata->>'block_height')::bigint > intent.solana_last_valid_block_height + 32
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
                  FROM public.signed_transaction_intents AS funded
                  JOIN public.chain_transactions AS landed
                    ON landed.id = withdrawal_transaction_id
                   AND landed.blockchain_id = funded.blockchain_id
                   AND landed.tx_hash = funded.tx_hash
                 WHERE funded.withdrawal_id = NEW.withdrawal_id
                   AND funded.blockchain_id = NEW.blockchain_id
                   AND funded.solana_rent_lamports > 0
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

-- After signed_transaction_intents_insert_guard, which reads the claim's lease: triggers fire in name order.
CREATE TRIGGER signed_transaction_intents_solana_guard BEFORE INSERT ON public.signed_transaction_intents
    FOR EACH ROW WHEN (NEW.protocol = 'solana') EXECUTE FUNCTION public.validate_new_solana_transaction_intent();
CREATE TRIGGER signed_transaction_intents_tron_guard BEFORE INSERT ON public.signed_transaction_intents
    FOR EACH ROW WHEN (NEW.protocol = 'tron') EXECUTE FUNCTION public.validate_new_tron_transaction_intent();
CREATE TRIGGER signed_transaction_intents_xrpl_guard BEFORE INSERT ON public.signed_transaction_intents
    FOR EACH ROW WHEN (NEW.protocol = 'xrpl') EXECUTE FUNCTION public.validate_new_xrpl_transaction_intent();

-- The runtime may lock an intent, which takes UPDATE on one column, and change nothing a no-send proof reads.
REVOKE UPDATE, DELETE ON public.signed_transaction_intents FROM fiatless_runtime;
GRANT UPDATE (created_at) ON public.signed_transaction_intents TO fiatless_runtime;

COMMIT;
