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

-- A token that skims in transit: the treasury paid the payout and the destination got less.
ALTER TABLE public.treasury_incidents
    DROP CONSTRAINT ck_treasury_incidents_kind;

ALTER TABLE public.treasury_incidents
    ADD CONSTRAINT ck_treasury_incidents_kind
    CHECK (kind IN ('outside_outflow', 'reserved_input_spent', 'fee_hold_overrun', 'transfer_shortfall'));

-- An operator's ruling on a payout whose transfer the chain left unclear; settlement then follows it.
CREATE TABLE public.withdrawal_settlement_rulings (
    withdrawal_id uuid NOT NULL REFERENCES public.withdrawals(id),
    blockchain_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    outcome text NOT NULL,
    audit_event_id uuid NOT NULL REFERENCES public.audit_events(id),
    created_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT withdrawal_settlement_rulings_pkey PRIMARY KEY (withdrawal_id, chain_transaction_id),
    CONSTRAINT fk_withdrawal_settlement_rulings_transaction
        FOREIGN KEY (chain_transaction_id, blockchain_id) REFERENCES public.chain_transactions (id, blockchain_id),
    CONSTRAINT ck_withdrawal_settlement_rulings_outcome CHECK (outcome IN ('delivered', 'failed'))
);

ALTER TABLE public.withdrawal_settlement_rulings OWNER TO fiatless_schema_owner;

-- What the destination lacks, negative, where the treasury paid exactly the payout and it got part; NULL otherwise.
CREATE FUNCTION public.withdrawal_transfer_shortfall(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS numeric
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT moved.credited - withdrawal.amount
      FROM public.withdrawals AS withdrawal
      JOIN public.chain_transactions AS landed
        ON landed.id = p_transaction_id
       AND landed.blockchain_id = withdrawal.blockchain_id
      JOIN public.chain_assets AS asset
        ON asset.id = withdrawal.chain_asset_id
       AND asset.blockchain_id = withdrawal.blockchain_id
      JOIN public.chain_signer_bindings AS signer
        ON signer.blockchain_id = withdrawal.blockchain_id
      LEFT JOIN public.chain_runtime_identities AS runtime
        ON runtime.blockchain_id = withdrawal.blockchain_id
     CROSS JOIN LATERAL (
        SELECT COALESCE(sum(effect.amount) FILTER (WHERE
                   CASE WHEN runtime.namespace IS NULL OR runtime.namespace = 'eip155'
                        THEN lower(effect.address) = lower(signer.main_address)
                        ELSE effect.address = signer.main_address END), 0) AS debited,
               COALESCE(sum(effect.amount) FILTER (WHERE
                   CASE WHEN runtime.namespace IS NULL OR runtime.namespace = 'eip155'
                        THEN lower(effect.address) = lower(withdrawal.destination_address)
                        ELSE effect.address = withdrawal.destination_address END), 0) AS credited
          FROM public.chain_events AS event
          JOIN public.chain_effects AS effect
            ON effect.event_id = event.id
           AND effect.blockchain_id = event.blockchain_id
         WHERE event.chain_transaction_id = landed.id
           AND event.blockchain_id = landed.blockchain_id
           AND event.block_hash = landed.inclusion_block_hash
           AND event.status = 'canonical'
           AND event.finality IN ('confirmed', 'finalized')
           AND effect.chain_asset_id = withdrawal.chain_asset_id
           AND effect.kind = 'balance_delta') AS moved
     WHERE withdrawal.id = p_withdrawal_id
       AND landed.succeeded
       AND runtime.namespace IS DISTINCT FROM 'bip122'
       AND NOT (asset.standard = 'xrpl_issued' AND
                asset.identity ->> 'issuer' IN (signer.main_address, withdrawal.destination_address))
       AND moved.debited = -withdrawal.amount
       AND moved.credited > 0
       AND moved.credited < withdrawal.amount
$$;

-- What a payout's transaction moved: paid (the debit and credit of its amount in one event; Bitcoin's debit is its
-- spent coins, an XRPL issuer has no line), short, nothing, failed or unclear; NULL with no verdict.
CREATE FUNCTION public.withdrawal_transfer_movement(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS text
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT CASE
           WHEN NOT landed.succeeded THEN 'failed'
           WHEN EXISTS (
                SELECT 1
                  FROM public.chain_events AS event
                 WHERE event.chain_transaction_id = landed.id
                   AND event.blockchain_id = landed.blockchain_id
                   AND event.block_hash = landed.inclusion_block_hash
                   AND event.status = 'canonical'
                   AND event.finality IN ('confirmed', 'finalized')
                   AND (NOT payout.evm OR event.event_kind = CASE asset.standard WHEN 'native' THEN 'evm_native_transfer'
                                                                                ELSE 'evm_erc20_transfer' END)
                   AND (payout.issuer = withdrawal.destination_address OR EXISTS (
                        SELECT 1
                          FROM public.chain_effects AS credit
                         WHERE credit.event_id = event.id
                           AND credit.blockchain_id = event.blockchain_id
                           AND credit.chain_asset_id = withdrawal.chain_asset_id
                           AND credit.kind = 'balance_delta'
                           AND credit.amount = withdrawal.amount
                           AND CASE WHEN payout.evm THEN lower(credit.address) = lower(withdrawal.destination_address)
                                    ELSE credit.address = withdrawal.destination_address END
                           AND (payout.atomic IS NULL OR
                                CASE WHEN credit.raw_amount ~ '^[1-9][0-9]*$' AND length(credit.raw_amount) <= 78
                                     THEN credit.raw_amount::numeric END = payout.atomic)))
                   AND (runtime.namespace = 'bip122' OR payout.issuer = signer.main_address OR EXISTS (
                        SELECT 1
                          FROM public.chain_effects AS debit
                         WHERE debit.event_id = event.id
                           AND debit.blockchain_id = event.blockchain_id
                           AND debit.chain_asset_id = withdrawal.chain_asset_id
                           AND debit.kind = 'balance_delta'
                           AND debit.amount = -withdrawal.amount
                           AND CASE WHEN payout.evm THEN lower(debit.address) = lower(signer.main_address)
                                    ELSE debit.address = signer.main_address END
                           AND (payout.atomic IS NULL OR
                                CASE WHEN debit.raw_amount ~ '^-[1-9][0-9]*$' AND length(debit.raw_amount) <= 79
                                     THEN debit.raw_amount::numeric END = -payout.atomic))))
           THEN 'paid'
           WHEN public.withdrawal_transfer_shortfall(p_withdrawal_id, p_transaction_id) IS NOT NULL THEN 'short'
           -- Only a decoder whose allowlist revision held the asset can show that none of it moved; revisions only grow.
           WHEN EXISTS (
                SELECT 1
                  FROM public.chain_events AS event
                 WHERE event.chain_transaction_id = landed.id
                   AND event.blockchain_id = landed.blockchain_id
                   AND event.block_hash = landed.inclusion_block_hash
                   AND event.status <> 'orphaned'
                   AND event.allowlist_revision >= asset.registered_revision
           ) AND NOT EXISTS (
                SELECT 1
                  FROM public.chain_events AS event
                  JOIN public.chain_effects AS moved
                    ON moved.event_id = event.id
                   AND moved.blockchain_id = event.blockchain_id
                 WHERE event.chain_transaction_id = landed.id
                   AND event.blockchain_id = landed.blockchain_id
                   AND event.block_hash = landed.inclusion_block_hash
                   AND event.status <> 'orphaned'
                   AND moved.chain_asset_id = withdrawal.chain_asset_id
                   AND moved.kind = 'balance_delta')
           THEN 'nothing'
           ELSE 'unclear'
           END
      FROM public.withdrawals AS withdrawal
      JOIN public.chain_transactions AS landed
        ON landed.id = p_transaction_id
       AND landed.blockchain_id = withdrawal.blockchain_id
      JOIN public.chain_assets AS asset
        ON asset.id = withdrawal.chain_asset_id
       AND asset.blockchain_id = withdrawal.blockchain_id
      JOIN public.chain_signer_bindings AS signer
        ON signer.blockchain_id = withdrawal.blockchain_id
      LEFT JOIN public.chain_runtime_identities AS runtime
        ON runtime.blockchain_id = withdrawal.blockchain_id
     CROSS JOIN LATERAL (
        SELECT runtime.namespace IS NULL OR runtime.namespace = 'eip155' AS evm,
               CASE WHEN asset.standard = 'xrpl_issued' THEN asset.identity ->> 'issuer' END AS issuer,
               CASE WHEN asset.amount_model = 'atomic_integer'
                    THEN withdrawal.amount * power(10::numeric, asset.decimals) END AS atomic) AS payout
     WHERE withdrawal.id = p_withdrawal_id
       AND landed.succeeded IS NOT NULL
$$;

-- What lets a payout's principal post: its transfer, a shortfall beside its incident, or an operator's ruling.
CREATE OR REPLACE FUNCTION public.withdrawal_transfer_delivered(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT CASE movement.kind
           WHEN 'paid' THEN TRUE
           WHEN 'short' THEN COALESCE(movement.ruled, EXISTS (
                SELECT 1
                  FROM public.withdrawals AS withdrawal
                  JOIN public.treasury_incidents AS incident
                    ON incident.chain_transaction_id = p_transaction_id
                   AND incident.blockchain_id = withdrawal.blockchain_id
                   AND incident.chain_asset_id = withdrawal.chain_asset_id
                   AND incident.kind = 'transfer_shortfall'
                 WHERE withdrawal.id = p_withdrawal_id
                   AND incident.amount = public.withdrawal_transfer_shortfall(p_withdrawal_id, p_transaction_id)))
           WHEN 'unclear' THEN COALESCE(movement.ruled, FALSE)
           ELSE FALSE
           END
      FROM (SELECT public.withdrawal_transfer_movement(p_withdrawal_id, p_transaction_id) AS kind,
                   (SELECT ruling.outcome = 'delivered'
                      FROM public.withdrawal_settlement_rulings AS ruling
                     WHERE ruling.withdrawal_id = p_withdrawal_id
                       AND ruling.chain_transaction_id = p_transaction_id) AS ruled) AS movement
$$;

-- The receipt's verdict, except a success that moved nothing failed and a ruling decides a short or unclear one.
CREATE OR REPLACE FUNCTION public.withdrawal_transaction_outcome(p_withdrawal_id uuid, p_transaction_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT CASE
           WHEN movement.kind IS NULL THEN NULL
           WHEN movement.kind IN ('failed', 'nothing') THEN FALSE
           WHEN movement.kind = 'paid' THEN TRUE
           ELSE COALESCE((
                SELECT ruling.outcome = 'delivered'
                  FROM public.withdrawal_settlement_rulings AS ruling
                 WHERE ruling.withdrawal_id = p_withdrawal_id
                   AND ruling.chain_transaction_id = p_transaction_id), TRUE)
           END
      FROM (SELECT public.withdrawal_transfer_movement(p_withdrawal_id, p_transaction_id) AS kind) AS movement
$$;

-- Only on a refused payout's own confirmed transaction, or a failed payout's own transaction its open reorg case
-- brought back, whose transfer the chain left short or unclear.
CREATE FUNCTION public.validate_withdrawal_settlement_ruling() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF NOT EXISTS (
        SELECT 1
          FROM public.withdrawals AS withdrawal
          JOIN public.chain_transactions AS landed
            ON landed.id = NEW.chain_transaction_id
           AND landed.blockchain_id = withdrawal.blockchain_id
          JOIN public.audit_events AS audit
            ON audit.id = NEW.audit_event_id
           AND audit.action = 'withdrawal.settlement_ruled'
           AND audit.target_id = withdrawal.id::text
         WHERE withdrawal.id = NEW.withdrawal_id
           AND withdrawal.blockchain_id = NEW.blockchain_id
           AND ((withdrawal.status IN ('broadcast', 'confirming') AND
                 withdrawal.last_error = 'settlement_refused' AND
                 landed.state = 'confirmed') OR
                (withdrawal.status = 'failed' AND landed.state <> 'reverted' AND EXISTS (
                    SELECT 1
                      FROM public.outbound_canonical_reorg_cases AS reorg
                     WHERE reorg.withdrawal_id = withdrawal.id
                       AND reorg.chain_transaction_id = landed.id
                       AND reorg.status <> 'resolved')))
           AND (EXISTS (
                    SELECT 1
                      FROM public.signed_transaction_intents AS signed
                     WHERE signed.withdrawal_id = withdrawal.id
                       AND signed.blockchain_id = withdrawal.blockchain_id
                       AND signed.tx_hash = landed.tx_hash)
                OR EXISTS (
                    SELECT 1
                      FROM public.bitcoin_transaction_intents AS signed
                     WHERE signed.withdrawal_id = withdrawal.id
                       AND signed.blockchain_id = withdrawal.blockchain_id
                       AND signed.txid = landed.tx_hash))
    ) THEN
        RAISE EXCEPTION 'a settlement ruling needs a refused payout''s own landed transaction and its audit event'
            USING ERRCODE = '23514';
    END IF;
    IF COALESCE(public.withdrawal_transfer_movement(NEW.withdrawal_id, NEW.chain_transaction_id), 'none')
       NOT IN ('short', 'unclear') THEN
        RAISE EXCEPTION 'the chain settles this payout by itself; a ruling decides only a short or unclear transfer'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER withdrawal_settlement_rulings_guard
    BEFORE INSERT ON public.withdrawal_settlement_rulings
    FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_settlement_ruling();

GRANT SELECT, INSERT ON public.withdrawal_settlement_rulings TO fiatless_runtime;
GRANT EXECUTE ON FUNCTION public.withdrawal_transfer_shortfall(uuid, uuid) TO fiatless_runtime;
GRANT EXECUTE ON FUNCTION public.withdrawal_transfer_movement(uuid, uuid) TO fiatless_runtime;

-- Version 79's guard; every family's principal posts on its transfer, read in one place.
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
                network_namespace := 'EVM';
            ELSE
                SELECT CASE identity.namespace WHEN 'eip155' THEN 'EVM' WHEN 'tron' THEN 'Tron'
                                               WHEN 'solana' THEN 'Solana' WHEN 'xrpl' THEN 'XRPL'
                                               WHEN 'bip122' THEN 'Bitcoin' END
                  INTO network_namespace
                  FROM public.chain_runtime_identities AS identity
                 WHERE identity.blockchain_id = NEW.blockchain_id;
            END IF;
            -- Every family pays by its transfer: its paired effects, a shortfall beside its incident, or a ruling.
            IF network_namespace IS NOT NULL AND
               NOT public.withdrawal_transfer_delivered(NEW.withdrawal_id, withdrawal_transaction_id) THEN
                RAISE EXCEPTION '% principal settlement requires exact canonical paired transfer effects', network_namespace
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

COMMIT;
