BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $migration$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 59 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$migration$;

-- Migration 59 — Solana SPL withdrawals, and the rent they cost.
--
-- Migration 46 refused any Solana withdrawal whose asset was not native, for a
-- reason it stated plainly: an SPL transfer needs an associated token account
-- for the destination, and that account may not exist. The consequence was a
-- deployment that could take SPL deposits — the canonical decoder has parsed
-- them since the scanner landed — and could never pay one out.
--
-- # The destination account, and who pays for it
--
-- A Solana wallet does not hold a token. A separate account holds it, derived
-- from (owner, mint), and it must be rent-exempt before anything can be sent to
-- it. If it does not exist the transfer simply fails, so this lane creates it in
-- the SAME transaction, idempotently — the instruction is a no-op if the account
-- appeared in the meantime, which is what stops a race from failing an otherwise
-- good payment and burning the blockhash window.
--
-- The treasury funds that account, and the amount is not small next to a
-- signature fee: roughly 0.00204 SOL against 0.000005. It has to reach the
-- ledger as its own cost. Folding it into the network fee was not available —
-- the fee posting must equal chain_transactions.fee exactly, which is the
-- signature fee and nothing else — and leaving it out entirely would state a
-- treasury balance higher than the chain's by the rent of every account this
-- system has ever created.
--
-- So rent becomes a third reservation purpose and a third settlement role, and
-- like the other two it is HELD at signing. Holding is the point: without it two
-- concurrent withdrawals can each believe the same lamports are theirs.
--
-- # What proves a rent posting
--
-- No chain reports rent as its own value. A payer's native debit is the fee plus
-- the rent as one number, so there is nothing to compare a rent posting against
-- the way the fee posting is compared against transaction.fee. What there IS, is
-- the immutable intent this system signed: it records the exact lamports it
-- funded the account with, and it is joined to the transaction that actually
-- landed. "We signed exactly this, and exactly this landed" is the same evidence
-- migration 45 accepted for Bitcoin's sender.

-- ── The rent hold ──────────────────────────────────────────────────────────

ALTER TABLE public.withdrawal_reservations
    DROP CONSTRAINT withdrawal_reservations_purpose_check;
ALTER TABLE public.withdrawal_reservations
    ADD CONSTRAINT withdrawal_reservations_purpose_check CHECK (
        purpose IN ('principal', 'network_fee', 'account_rent')
    );

-- The settlement posting role that consumes it. Every other arm is restated
-- verbatim: this constraint is what pairs a source_type with the roles and
-- foreign keys it may carry, and dropping any of that would admit a posting
-- pointing at nothing.
ALTER TABLE public.project_asset_postings
    DROP CONSTRAINT ck_project_asset_postings_source;
ALTER TABLE public.project_asset_postings
    ADD CONSTRAINT ck_project_asset_postings_source CHECK (
        (
            source_type = 'chain_effect' AND chain_effect_id IS NOT NULL AND
            withdrawal_id IS NULL AND audit_event_id IS NULL AND
            reverses_posting_id IS NULL AND
            role IN ('chain_effect', 'network_fee', 'rent', 'issuer_fee')
        ) OR (
            source_type = 'withdrawal_settlement' AND chain_effect_id IS NULL AND
            withdrawal_id IS NOT NULL AND audit_event_id IS NULL AND
            reverses_posting_id IS NULL AND
            role IN ('principal', 'network_fee', 'rent')
        ) OR (
            source_type = 'operator_adjustment' AND chain_effect_id IS NULL AND
            withdrawal_id IS NULL AND audit_event_id IS NOT NULL AND
            reverses_posting_id IS NULL AND role = 'adjustment'
        ) OR (
            source_type = 'reversal' AND chain_effect_id IS NULL AND
            withdrawal_id IS NULL AND audit_event_id IS NOT NULL AND
            reverses_posting_id IS NOT NULL AND role = 'reversal'
        )
    );

-- ── What an SPL intent records ─────────────────────────────────────────────

ALTER TABLE public.solana_transaction_intents
    ALTER COLUMN amount_lamports DROP NOT NULL,
    -- Mints and token accounts are base58 pubkeys, CASE SIGNIFICANT.
    ADD COLUMN token_mint TEXT
        CHECK (token_mint ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'),
    -- The token's OWN atomic unit, at the mint's decimals — not lamports. A
    -- u64 is the protocol's ceiling for a token amount.
    ADD COLUMN token_amount NUMERIC(78, 0)
        CHECK (token_amount > 0 AND token_amount <= 18446744073709551615),
    ADD COLUMN source_token_account TEXT
        CHECK (source_token_account ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'),
    ADD COLUMN destination_token_account TEXT
        CHECK (destination_token_account ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'),
    -- Lamports this transaction funded the destination account with, and zero
    -- when the account already existed. Bounded well above a token account's
    -- rent-exempt minimum and well below anything that could be a payment.
    ADD COLUMN rent_lamports BIGINT NOT NULL DEFAULT 0
        CHECK (rent_lamports >= 0 AND rent_lamports <= 100000000);

-- One intent describes ONE asset. A row carrying both a lamport amount and a
-- token amount would leave which one was signed up to whoever read it, and the
-- two settle against different ledger accounts.
ALTER TABLE public.solana_transaction_intents
    ADD CONSTRAINT ck_solana_transaction_intents_asset_shape CHECK (
        (
            amount_lamports IS NOT NULL AND token_mint IS NULL AND
            token_amount IS NULL AND source_token_account IS NULL AND
            destination_token_account IS NULL AND rent_lamports = 0
        ) OR (
            amount_lamports IS NULL AND token_mint IS NOT NULL AND
            token_amount IS NOT NULL AND source_token_account IS NOT NULL AND
            destination_token_account IS NOT NULL AND
            source_token_account <> destination_token_account
        )
    );

CREATE OR REPLACE FUNCTION public.validate_new_solana_transaction_intent()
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
    asset_mint TEXT;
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
        IF NEW.amount_lamports IS NULL THEN
            RAISE EXCEPTION 'a native Solana intent must carry a lamport amount'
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

CREATE OR REPLACE FUNCTION public.validate_project_asset_posting_reference()
RETURNS trigger
LANGUAGE plpgsql
AS $$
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
    transaction_chain_code TEXT;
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
               chain.code,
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
               transaction_chain_code,
               signer_main_address
          FROM withdrawals withdrawal
          JOIN chain_transactions transaction
            ON transaction.id = withdrawal.chain_transaction_id
           AND transaction.blockchain_id = withdrawal.blockchain_id
          JOIN blockchains blockchain ON blockchain.id = withdrawal.blockchain_id
          JOIN chains chain ON chain.id = blockchain.chain_id
          JOIN chain_assets withdrawal_asset_definition
            ON withdrawal_asset_definition.id = withdrawal.chain_asset_id
           AND withdrawal_asset_definition.blockchain_id = withdrawal.blockchain_id
          LEFT JOIN chain_signer_bindings signer
            ON signer.blockchain_id = withdrawal.blockchain_id
         WHERE withdrawal.id = NEW.withdrawal_id
           AND withdrawal.project_id = NEW.project_id
           AND withdrawal.blockchain_id = NEW.blockchain_id;
        IF NOT FOUND OR transaction_state <> 'confirmed' OR NEW.direction <> 'debit' THEN
            RAISE EXCEPTION 'withdrawal settlement requires one confirmed chain transaction debit'
                USING ERRCODE = '23514';
        END IF;
        IF NOT EXISTS (
            SELECT 1
              FROM project_chain_transaction_roles visibility
             WHERE visibility.project_id = NEW.project_id
               AND visibility.chain_transaction_id = withdrawal_transaction_id
               AND visibility.blockchain_id = NEW.blockchain_id
               AND visibility.role = 'withdrawal'
        ) THEN
            RAISE EXCEPTION 'withdrawal settlement requires project visibility with withdrawal role'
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
            IF transaction_chain_code IN ('ethereum', 'bsc') OR
               transaction_chain_code ~ '^evm-[1-9][0-9]*$' THEN
                IF transaction_succeeded IS DISTINCT FROM TRUE OR
                   signer_main_address IS NULL OR
                   lower(transaction_sender) IS DISTINCT FROM lower(signer_main_address) OR
                   withdrawal_asset_standard NOT IN ('native', 'evm_erc20') THEN
                    RAISE EXCEPTION 'EVM principal settlement requires a successful bound-signer transaction'
                        USING ERRCODE = '23514';
                END IF;
                IF NOT EXISTS (
                    SELECT 1
                      FROM chain_events event
                     WHERE event.chain_transaction_id = withdrawal_transaction_id
                       AND event.blockchain_id = NEW.blockchain_id
                       AND event.status = 'canonical'
                       AND event.finality IN ('confirmed', 'finalized')
                       AND event.event_kind = CASE withdrawal_asset_standard
                           WHEN 'native' THEN 'evm_native_transfer'
                           ELSE 'evm_erc20_transfer'
                       END
                       AND EXISTS (
                           SELECT 1
                             FROM chain_effects debit_effect
                            WHERE debit_effect.event_id = event.id
                              AND debit_effect.blockchain_id = event.blockchain_id
                              AND debit_effect.chain_asset_id = withdrawal_asset
                              AND debit_effect.kind = 'balance_delta'
                              AND lower(debit_effect.address) = lower(signer_main_address)
                              AND debit_effect.amount = -referenced_amount
                              AND CASE
                                  WHEN debit_effect.raw_amount ~ '^-[1-9][0-9]*$' AND
                                       length(debit_effect.raw_amount) <= 79
                                  THEN debit_effect.raw_amount::numeric
                              END =
                                  -referenced_amount * power(10::numeric, withdrawal_asset_decimals)
                       )
                       AND EXISTS (
                           SELECT 1
                             FROM chain_effects credit_effect
                            WHERE credit_effect.event_id = event.id
                              AND credit_effect.blockchain_id = event.blockchain_id
                              AND credit_effect.chain_asset_id = withdrawal_asset
                              AND credit_effect.kind = 'balance_delta'
                              AND lower(credit_effect.address) = lower(withdrawal_destination)
                              AND credit_effect.amount = referenced_amount
                              AND CASE
                                  WHEN credit_effect.raw_amount ~ '^[1-9][0-9]*$' AND
                                       length(credit_effect.raw_amount) <= 78
                                  THEN credit_effect.raw_amount::numeric
                              END =
                                  referenced_amount * power(10::numeric, withdrawal_asset_decimals)
                       )
                ) THEN
                    RAISE EXCEPTION 'EVM principal settlement requires exact canonical paired transfer effects'
                        USING ERRCODE = '23514';
                END IF;
            END IF;
        ELSIF NEW.role = 'network_fee' THEN
            expected_purpose := 'network_fee';
            -- Resolve the network's FAMILY rather than refusing everything that
            -- is not EVM. The two legacy chain-code tests are kept so a network
            -- provisioned before runtime identities existed still settles.
            IF transaction_chain_code IN ('ethereum', 'bsc') OR
               transaction_chain_code ~ '^evm-[1-9][0-9]*$' THEN
                network_namespace := 'eip155';
            ELSE
                SELECT identity.namespace
                  INTO network_namespace
                  FROM public.chain_runtime_identities AS identity
                 WHERE identity.blockchain_id = NEW.blockchain_id
                   AND identity.activated_at <= clock_timestamp();
                IF NOT FOUND THEN
                    RAISE EXCEPTION
                        'withdrawal network-fee settlement requires a canonical runtime identity'
                        USING ERRCODE = '23514';
                END IF;
            END IF;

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
                );
            ELSE
                sender_proved := signer_main_address IS NOT NULL AND
                    (CASE WHEN folds_case THEN lower(transaction_sender)
                          ELSE transaction_sender END)
                    IS NOT DISTINCT FROM
                    (CASE WHEN folds_case THEN lower(signer_main_address)
                          ELSE signer_main_address END);
            END IF;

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
            -- Rent has no effect of its own to compare against: a payer's native
            -- debit is the fee plus the rent as one number. What can be compared
            -- is the immutable intent this system signed against the transaction
            -- that actually landed -- the same evidence Bitcoin's sender rests
            -- on above. An intent that funded nothing (rent_lamports = 0) proves
            -- no cost, so it can back no posting.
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
                   AND funded.rent_lamports =
                       NEW.amount * power(10::numeric, native_decimals)
            ) THEN
                RAISE EXCEPTION 'rent settlement requires the landed intent that funded the account'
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
               AND reservation.project_id = NEW.project_id
               AND reservation.blockchain_id = NEW.blockchain_id
               AND reservation.chain_asset_id = NEW.chain_asset_id
               AND reservation.purpose = expected_purpose
               AND (
                   (expected_purpose = 'principal' AND reservation.amount = NEW.amount) OR
                   (expected_purpose = 'network_fee' AND reservation.amount >= NEW.amount) OR
                   -- Exactly, not at least. The fee is allowed to come in under
                   -- its hold because the chain reports what it actually cost;
                   -- rent is posted at the amount that was held, so a mismatch
                   -- means the two were computed from different things.
                   (expected_purpose = 'account_rent' AND reservation.amount = NEW.amount)
               )
        ) THEN
            RAISE EXCEPTION 'withdrawal settlement posting requires one matching consumed reservation'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'operator_adjustment' THEN
        SELECT audit.project_id
          INTO referenced_project
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND OR referenced_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'operator adjustment requires a project-scoped audit event'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'reversal' THEN
        SELECT original.amount,
               CASE WHEN original.direction = 'credit' THEN 'debit' ELSE 'credit' END
          INTO referenced_amount, referenced_direction
          FROM project_asset_postings original
         WHERE original.id = NEW.reverses_posting_id
           AND original.project_asset_account_id = NEW.project_asset_account_id;
        SELECT audit.project_id
          INTO referenced_project
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF referenced_amount IS NULL OR referenced_amount IS DISTINCT FROM NEW.amount OR
           referenced_direction IS DISTINCT FROM NEW.direction OR
           referenced_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'reversal must exactly invert one posting and have project-scoped audit provenance'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported project asset posting source %', NEW.source_type
            USING ERRCODE = '23514';
    END CASE;
    RETURN NEW;
END;
$$;

COMMIT;
