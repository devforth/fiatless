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

-- Set while the token refuses the treasury's own transfers (its issuer's freeze or pause): payable reads 0.
ALTER TABLE public.treasury_custody ADD COLUMN transfer_refused_at timestamp with time zone;

-- The payout itself: the treasury's debit and the destination's credit of its exact amount in one canonical event.
CREATE FUNCTION public.withdrawal_transfer_delivered(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.withdrawals AS withdrawal
          JOIN public.chain_assets AS asset
            ON asset.id = withdrawal.chain_asset_id
           AND asset.blockchain_id = withdrawal.blockchain_id
          JOIN public.chain_signer_bindings AS signer
            ON signer.blockchain_id = withdrawal.blockchain_id
          JOIN public.chain_events AS event
            ON event.chain_transaction_id = p_transaction_id
           AND event.blockchain_id = withdrawal.blockchain_id
           AND event.status = 'canonical'
           AND event.finality IN ('confirmed', 'finalized')
          JOIN public.chain_effects AS debit
            ON debit.event_id = event.id
           AND debit.blockchain_id = event.blockchain_id
           AND debit.chain_asset_id = withdrawal.chain_asset_id
           AND debit.kind = 'balance_delta'
           AND debit.address = signer.main_address
           AND debit.amount = -withdrawal.amount
          JOIN public.chain_effects AS credit
            ON credit.event_id = event.id
           AND credit.blockchain_id = event.blockchain_id
           AND credit.chain_asset_id = withdrawal.chain_asset_id
           AND credit.kind = 'balance_delta'
           AND credit.address = withdrawal.destination_address
           AND credit.amount = withdrawal.amount
         WHERE withdrawal.id = p_withdrawal_id
           AND CASE WHEN debit.raw_amount ~ '^-[1-9][0-9]*$' AND length(debit.raw_amount) <= 79
                    THEN debit.raw_amount::numeric END = -withdrawal.amount * power(10::numeric, asset.decimals)
           AND CASE WHEN credit.raw_amount ~ '^[1-9][0-9]*$' AND length(credit.raw_amount) <= 78
                    THEN credit.raw_amount::numeric END = withdrawal.amount * power(10::numeric, asset.decimals))
$$;

-- The receipt's verdict, except a Tron success that moved none of the payout's asset failed (a TRC-20 returning false).
CREATE FUNCTION public.withdrawal_transaction_outcome(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT CASE
           WHEN landed.succeeded AND runtime.namespace = 'tron' AND NOT EXISTS (
                SELECT 1
                  FROM public.withdrawals AS withdrawal
                  JOIN public.chain_signer_bindings AS signer
                    ON signer.blockchain_id = withdrawal.blockchain_id
                  JOIN public.chain_events AS event
                    ON event.chain_transaction_id = landed.id
                   AND event.blockchain_id = landed.blockchain_id
                   AND event.block_hash = landed.inclusion_block_hash
                   AND event.status <> 'orphaned'
                  JOIN public.chain_effects AS moved
                    ON moved.event_id = event.id
                   AND moved.blockchain_id = event.blockchain_id
                   AND moved.chain_asset_id = withdrawal.chain_asset_id
                   AND moved.kind = 'balance_delta'
                   AND moved.address = signer.main_address
                   AND moved.amount < 0
                 WHERE withdrawal.id = p_withdrawal_id)
           THEN FALSE
           ELSE landed.succeeded
           END
      FROM public.chain_transactions AS landed
      LEFT JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = landed.blockchain_id
     WHERE landed.id = p_transaction_id
$$;

GRANT EXECUTE ON FUNCTION public.withdrawal_transfer_delivered(uuid, uuid) TO fiatless_runtime;
GRANT EXECUTE ON FUNCTION public.withdrawal_transaction_outcome(uuid, uuid) TO fiatless_runtime;

-- Version 63's guard; a Tron principal needs its transfer and a fee posts on the transaction's outcome.
CREATE OR REPLACE FUNCTION public.validate_project_asset_posting_reference() RETURNS trigger
    LANGUAGE plpgsql
    AS $_$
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
            -- A Tron call can succeed and move nothing: only its transfer proves a Tron payout paid.
            IF EXISTS (
                SELECT 1
                  FROM public.chain_runtime_identities AS identity
                 WHERE identity.blockchain_id = NEW.blockchain_id
                   AND identity.namespace = 'tron'
            ) AND NOT public.withdrawal_transfer_delivered(NEW.withdrawal_id, withdrawal_transaction_id) THEN
                RAISE EXCEPTION 'Tron principal settlement requires exact canonical paired transfer effects'
                    USING ERRCODE = '23514';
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
$_$;

-- Version 65's guards; a re-inclusion's outcome is the transaction's outcome, not its receipt alone.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    unchanged public.withdrawals;
    outcome_changed BOOLEAN := FALSE;
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.source IS DISTINCT FROM OLD.source OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.destination_type IS DISTINCT FROM OLD.destination_type OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.destination_tag IS DISTINCT FROM OLD.destination_tag OR
       NEW.destination_memo IS DISTINCT FROM OLD.destination_memo OR
       NEW.fee_policy IS DISTINCT FROM OLD.fee_policy OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('confirmed', 'failed') AND NEW.status IN ('confirmed', 'failed') AND
       NEW.status <> OLD.status AND
       (NEW.status = 'confirmed' OR NEW.failure_code = 'protocol_execution_failed') THEN
        unchanged := NEW;
        unchanged.status := OLD.status;
        unchanged.failure_code := OLD.failure_code;
        unchanged.failure_message := OLD.failure_message;
        unchanged.failure_retryable := OLD.failure_retryable;
        unchanged.completed_at := OLD.completed_at;
        unchanged.updated_at := OLD.updated_at;
        outcome_changed := unchanged IS NOT DISTINCT FROM OLD AND EXISTS (
            SELECT 1
              FROM public.outbound_canonical_reorg_cases AS reorg
              JOIN public.chain_transactions AS landed
                ON landed.id = reorg.chain_transaction_id
               AND landed.blockchain_id = reorg.blockchain_id
             WHERE reorg.withdrawal_id = OLD.id
               AND reorg.status IN ('open', 'reappeared')
               AND landed.state = 'confirmed'
               AND public.withdrawal_transaction_outcome(OLD.id, landed.id) = (NEW.status = 'confirmed'));
    END IF;

    IF OLD.status IN ('confirmed', 'failed', 'cancelled') AND NEW IS DISTINCT FROM OLD AND
       NOT outcome_changed THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed')) OR
        -- Version 31: every account-model family proves its own absence. The
        -- three read different sidecars and are exclusive by construction, each
        -- requiring an intent of its own family.
        (OLD.status = 'broadcast' AND NEW.status = 'queued' AND (
         public.xrpl_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.solana_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.tron_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id))) OR
        -- A queued XRPL withdrawal may follow its own transaction onto the
        -- chain, and only the exact hash it signed.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.signed_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.tx_hash
                -- Migration 68's guard, reproduced. A reverted row is not a
                -- landing; dropping this here would silently widen the XRPL
                -- lane while adding the Bitcoin one.
                AND landed.state <> 'reverted'
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.protocol = 'xrpl'
                AND signed.tx_hash = NEW.tx_hash)) OR
        -- And so may a queued Bitcoin withdrawal, over any of its own intents:
        -- they all spend one reservation, so they name one payment.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.bitcoin_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.txid
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.txid = NEW.tx_hash
                AND landed.state <> 'reverted')) OR
        outcome_changed
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.protect_outbound_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    expected_compensations BIGINT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound canonical reorg cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.chain_transaction_id IS DISTINCT FROM OLD.chain_transaction_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.evm_nonce_allocation_id IS DISTINCT FROM OLD.evm_nonce_allocation_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
       NEW.former_withdrawal_status IS DISTINCT FROM OLD.former_withdrawal_status OR
       NEW.former_transaction_state IS DISTINCT FROM OLD.former_transaction_state OR
       NEW.former_inclusion_block_id IS DISTINCT FROM OLD.former_inclusion_block_id OR
       NEW.former_inclusion_position IS DISTINCT FROM OLD.former_inclusion_position OR
       NEW.former_inclusion_block_hash IS DISTINCT FROM OLD.former_inclusion_block_hash OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.audit_event_id IS DISTINCT FROM OLD.audit_event_id OR
       NEW.detected_at IS DISTINCT FROM OLD.detected_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbound canonical reorg identity and evidence are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'resolved' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'resolved outbound canonical reorg cases are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'canonical reorg case updates require a lifecycle transition'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'open' AND NEW.status IN ('reappeared', 'operator_attention')) OR
        (OLD.status = 'reappeared' AND NEW.status IN ('operator_attention', 'resolved')) OR
        (OLD.status IN ('open', 'operator_attention') AND NEW.status = 'resolved' AND
         NEW.superseded_reason_code IS NOT NULL)
    ) THEN
        RAISE EXCEPTION 'invalid outbound canonical reorg status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'open' AND NEW.status = 'reappeared' AND NOT EXISTS (
        SELECT 1
          FROM chain_transactions transaction
          JOIN chain_blocks block
            ON block.id = transaction.inclusion_block_id
           AND block.blockchain_id = transaction.blockchain_id
           AND block.block_hash = transaction.inclusion_block_hash
         WHERE transaction.id = NEW.chain_transaction_id
           AND transaction.blockchain_id = NEW.blockchain_id
           AND transaction.tx_hash = NEW.tx_hash
           AND transaction.state = 'confirmed'
           AND transaction.succeeded IS NOT NULL
           AND block.status = 'canonical'
           AND EXISTS (
               SELECT 1
                 FROM chain_events event
                WHERE event.chain_transaction_id = transaction.id
                  AND event.blockchain_id = transaction.blockchain_id
                  AND event.block_id = block.id
                  AND event.block_hash = block.block_hash
                  AND event.status = 'canonical'
           )
    ) THEN
        RAISE EXCEPTION 'canonical reappearance requires the exact confirmed transaction and canonical inclusion'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'reappeared' AND NEW.status = 'resolved' THEN
        -- Counted, not assumed. Two is what a native transfer settles; an SPL
        -- payment that opened a token account settles three, and a failed one
        -- settles only its fee. The roots are immutable and there is one set per
        -- withdrawal, so this is the exact number of debits to undo and redo.
        SELECT count(*) INTO expected_compensations
          FROM project_asset_postings root
         WHERE root.withdrawal_id = NEW.withdrawal_id
           AND root.source_type = 'withdrawal_settlement'
           AND (NEW.former_withdrawal_status <> 'failed' OR root.role = 'network_fee');
        IF (
            (
                SELECT count(*)
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'orphan_reversal'
            ) <> expected_compensations OR
            (
                SELECT count(*)
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'reappearance_redebit'
            ) <> expected_compensations OR
            EXISTS (
                SELECT 1
                  FROM outbound_canonical_reorg_posting_links orphan_link
                 WHERE orphan_link.case_id = NEW.id
                   AND orphan_link.role = 'orphan_reversal'
                   AND NOT EXISTS (
                       SELECT 1
                         FROM outbound_canonical_reorg_posting_links redebit_link
                         JOIN project_asset_postings redebit
                           ON redebit.id = redebit_link.posting_id
                        WHERE redebit_link.case_id = NEW.id
                          AND redebit_link.role = 'reappearance_redebit'
                          AND redebit.reverses_posting_id = orphan_link.posting_id
                   )
            )
        ) THEN
            RAISE EXCEPTION 'canonical reorg resolution requires complete append-only compensation evidence'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.former_withdrawal_status IN ('confirmed', 'failed') AND NOT EXISTS (
            SELECT 1
              FROM withdrawals withdrawal
              JOIN chain_transactions transaction
                ON transaction.id = NEW.chain_transaction_id
               AND transaction.blockchain_id = NEW.blockchain_id
             WHERE withdrawal.id = NEW.withdrawal_id
               AND withdrawal.status = CASE WHEN public.withdrawal_transaction_outcome(NEW.withdrawal_id, transaction.id)
                                            THEN 'confirmed' ELSE 'failed' END
        ) THEN
            RAISE EXCEPTION 'a settled payout''s reorg case resolves only once the payout carries its transaction''s outcome'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    -- Superseded. A settled payout's reversal credits would turn spendable while its bytes can still land.
    IF OLD.status IN ('open', 'operator_attention') AND NEW.status = 'resolved' THEN
        IF NEW.former_withdrawal_status IN ('confirmed', 'failed') AND EXISTS (
            SELECT 1
              FROM chain_transactions transaction
             WHERE transaction.id = NEW.chain_transaction_id
               AND transaction.blockchain_id = NEW.blockchain_id
               AND transaction.state <> 'reverted'
               AND public.withdrawal_transaction_outcome(NEW.withdrawal_id, transaction.id)
                   <> (NEW.former_withdrawal_status = 'confirmed')
        ) THEN
            -- Its bytes landed the other way and can land no more: the payout keeps what it settled.
            IF EXISTS (
                SELECT 1
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'orphan_reversal'
                   AND NOT EXISTS (
                       SELECT 1
                         FROM project_asset_postings redebit
                        WHERE redebit.reverses_posting_id = link.posting_id
                   )
            ) THEN
                RAISE EXCEPTION 'a settled payout''s case ends by hand only once its reversed settlement is re-debited'
                    USING ERRCODE = '23514';
            END IF;
        ELSE
            IF NEW.former_withdrawal_status NOT IN ('broadcast', 'confirming') THEN
                RAISE EXCEPTION 'a settled payout''s reorg case ends only when its transaction confirms again'
                    USING ERRCODE = '23514';
            END IF;
            IF NOT EXISTS (
                SELECT 1
                  FROM chain_transactions transaction
                 WHERE transaction.id = NEW.chain_transaction_id
                   AND transaction.blockchain_id = NEW.blockchain_id
                   AND transaction.state = 'reverted'
            ) THEN
                RAISE EXCEPTION 'a reorg case whose transaction is back on chain ends by its reappearance'
                    USING ERRCODE = '23514';
            END IF;
            -- While the nonce is free the exact bytes can still land; EVM settlement would trip over them.
            IF NEW.evm_nonce_allocation_id IS NOT NULL AND NOT EXISTS (
                SELECT 1
                  FROM evm_nonce_allocations allocation
                 WHERE allocation.id = NEW.evm_nonce_allocation_id
                   AND allocation.status = 'replaced'
            ) THEN
                RAISE EXCEPTION 'an EVM reorg case is superseded only once its nonce is proven taken'
                    USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;
    IF OLD.reappeared_at IS NOT NULL AND NEW.reappeared_at IS DISTINCT FROM OLD.reappeared_at THEN
        RAISE EXCEPTION 'canonical reappearance evidence is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.operator_attention_at IS NOT NULL AND
       NEW.operator_attention_at IS DISTINCT FROM OLD.operator_attention_at THEN
        RAISE EXCEPTION 'canonical reorg operator-attention evidence is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'canonical reorg update time cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
