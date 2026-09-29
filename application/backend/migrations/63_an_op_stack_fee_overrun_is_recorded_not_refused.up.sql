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

-- On an OP-stack network a leg also holds the L1 data and operator fee the GasPriceOracle prices, inside its maximum.
ALTER TABLE public.evm_sweep_native_plans
    ADD COLUMN rollup_fee_atomic numeric DEFAULT 0 NOT NULL;

ALTER TABLE public.evm_sweep_native_plans
    ADD CONSTRAINT ck_evm_sweep_native_plans_rollup_fee
    CHECK (((rollup_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (rollup_fee_atomic >= (0)::numeric) AND (rollup_fee_atomic = trunc(rollup_fee_atomic)) AND (rollup_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric) AND ((rollup_fee_atomic = (0)::numeric) OR ((fee_mode)::text = ANY (ARRAY['legacy'::text, 'eip1559'::text]))));

ALTER TABLE public.evm_sweep_native_plans
    DROP CONSTRAINT ck_evm_sweep_native_plans_fee_shape;

ALTER TABLE public.evm_sweep_native_plans
    ADD CONSTRAINT ck_evm_sweep_native_plans_fee_shape
    CHECK (((((fee_mode)::text = 'none'::text) AND ((fee_policy)::text = 'none'::text) AND ((fee_provider)::text = ''::text) AND (fee_policy_digest = ''::text) AND (fee_observed_block_position = 0) AND (fee_observed_block_hash = ''::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = (0)::numeric)) OR (((fee_mode)::text = 'legacy'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit > 0) AND (legacy_gas_price_atomic > (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = (((gas_limit)::numeric * legacy_gas_price_atomic) + rollup_fee_atomic))) OR (((fee_mode)::text = 'eip1559'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (gas_limit > 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic > (0)::numeric) AND (max_fee_per_gas_atomic >= max_priority_fee_atomic) AND (maximum_fee_atomic = (((gas_limit)::numeric * max_fee_per_gas_atomic) + rollup_fee_atomic))) OR (((fee_mode)::text = 'tron_resource'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'solana_lamports'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'xrpl_drops'::text) AND ((fee_policy)::text = ANY (ARRAY[('slow'::character varying)::text, ('normal'::character varying)::text, ('fast'::character varying)::text])) AND (fee_policy_digest ~ '^sha256:[0-9a-f]{64}$'::text) AND ((fee_provider)::text ~ '^[a-z0-9][a-z0-9._-]{0,99}$'::text) AND (fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric))));

ALTER TABLE public.evm_sweep_erc20_plan_legs
    ADD COLUMN rollup_fee_atomic numeric DEFAULT 0 NOT NULL;

ALTER TABLE public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_rollup_fee
    CHECK (((rollup_fee_atomic)::text <> ALL (ARRAY['NaN'::text, 'Infinity'::text, '-Infinity'::text])) AND (rollup_fee_atomic >= (0)::numeric) AND (rollup_fee_atomic = trunc(rollup_fee_atomic)) AND (rollup_fee_atomic <= '115792089237316195423570985008687907853269984665640564039457584007913129639935'::numeric) AND ((rollup_fee_atomic = (0)::numeric) OR ((fee_mode)::text = ANY (ARRAY['legacy'::text, 'eip1559'::text]))));

ALTER TABLE public.evm_sweep_erc20_plan_legs
    DROP CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_shape;

ALTER TABLE public.evm_sweep_erc20_plan_legs
    ADD CONSTRAINT ck_evm_sweep_erc20_plan_legs_fee_shape
    CHECK (((((fee_mode)::text = 'legacy'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit > 0) AND (legacy_gas_price_atomic > (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic = (((gas_limit)::numeric * legacy_gas_price_atomic) + rollup_fee_atomic))) OR (((fee_mode)::text = 'eip1559'::text) AND (gas_limit > 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic > (0)::numeric) AND (max_fee_per_gas_atomic >= max_priority_fee_atomic) AND (maximum_fee_atomic = (((gas_limit)::numeric * max_fee_per_gas_atomic) + rollup_fee_atomic))) OR (((fee_mode)::text = 'tron_resource'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric)) OR (((fee_mode)::text = 'solana_lamports'::text) AND (fee_observed_base_fee_atomic = (0)::numeric) AND (gas_limit = 0) AND (legacy_gas_price_atomic = (0)::numeric) AND (max_priority_fee_atomic = (0)::numeric) AND (max_fee_per_gas_atomic = (0)::numeric) AND (maximum_fee_atomic > (0)::numeric))));

-- The L1 fee follows L1 after signing, so no hold bounds it: a fee past its hold is charged as the chain took it,
-- and this incident names the excess, negative, on the transaction.
ALTER TABLE public.treasury_incidents
    DROP CONSTRAINT ck_treasury_incidents_kind;

ALTER TABLE public.treasury_incidents
    ADD CONSTRAINT ck_treasury_incidents_kind CHECK (kind IN ('outside_outflow', 'reserved_input_spent', 'fee_hold_overrun'));

CREATE OR REPLACE FUNCTION public.protect_withdrawal_reservation() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    posting_account UUID;
    posting_withdrawal UUID;
    posting_blockchain UUID;
    posting_asset UUID;
    posting_amount NUMERIC;
    posting_direction VARCHAR(8);
    posting_role VARCHAR(32);
    posting_source VARCHAR(32);
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'withdrawal reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.project_asset_account_id IS DISTINCT FROM OLD.project_asset_account_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.purpose IS DISTINCT FROM OLD.purpose OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.withdrawal_fencing_token IS DISTINCT FROM OLD.withdrawal_fencing_token OR
       NEW.reservation_token IS DISTINCT FROM OLD.reservation_token OR
       NEW.reserved_by IS DISTINCT FROM OLD.reserved_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal reservation identity and amount are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('consumed', 'released') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal withdrawal reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        OLD.status = 'active' AND NEW.status IN ('consumed', 'released')
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal reservation status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'consumed' THEN
        SELECT project_asset_account_id, withdrawal_id, blockchain_id, chain_asset_id, amount, direction, role, source_type
          INTO posting_account, posting_withdrawal, posting_blockchain, posting_asset, posting_amount, posting_direction, posting_role, posting_source
          FROM project_asset_postings
         WHERE id = NEW.settlement_posting_id;
        IF NOT FOUND OR
           posting_account IS DISTINCT FROM NEW.project_asset_account_id OR
           posting_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
           posting_blockchain IS DISTINCT FROM NEW.blockchain_id OR
           posting_asset IS DISTINCT FROM NEW.chain_asset_id OR
           posting_direction <> 'debit' OR
           (posting_amount > NEW.amount AND NOT (
               -- An OP-stack L1 fee can outgrow its hold after signing: the overrun is named, never refused.
               NEW.purpose = 'network_fee' AND EXISTS (
                   SELECT 1
                     FROM public.withdrawals AS withdrawal
                     JOIN public.treasury_incidents AS incident
                       ON incident.chain_transaction_id = withdrawal.chain_transaction_id
                      AND incident.blockchain_id = withdrawal.blockchain_id
                    WHERE withdrawal.id = NEW.withdrawal_id
                      AND incident.chain_asset_id = NEW.chain_asset_id
                      AND incident.kind = 'fee_hold_overrun'
                      AND incident.amount = NEW.amount - posting_amount))) OR
           posting_source <> 'withdrawal_settlement' OR
           (NEW.purpose = 'principal' AND (
               posting_role <> 'principal' OR
               posting_amount IS DISTINCT FROM NEW.amount
           )) OR
           (NEW.purpose = 'network_fee' AND posting_role <> 'network_fee') THEN
            RAISE EXCEPTION 'reservation consumption must reference its matching settlement debit within the held amount'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    -- Version 53: released for a consumed nonce only once its payout's allocation is proven replaced.
    IF NEW.status = 'released' AND OLD.status = 'active' AND
       NEW.release_reason_code = 'nonce_consumed_elsewhere' AND NOT EXISTS (
        SELECT 1
          FROM public.evm_nonce_allocations AS allocation
         WHERE allocation.withdrawal_id = NEW.withdrawal_id
           AND allocation.blockchain_id = NEW.blockchain_id
           AND allocation.status = 'replaced'
    ) THEN
        RAISE EXCEPTION 'a payout hold is released for a consumed nonce only once its nonce is proven taken'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;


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


CREATE OR REPLACE FUNCTION public.protect_evm_sweep_fee_settlement()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    posting_direction TEXT;
    posting_account UUID;
    posting_asset UUID;
    posting_role TEXT;
    posting_amount NUMERIC;
    hold_account UUID;
    hold_asset UUID;
    hold_amount NUMERIC;
    hold_status TEXT;
    settled_total NUMERIC;
    execution_status TEXT;
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        RAISE EXCEPTION 'EVM sweep fee settlements are immutable'
            USING ERRCODE = '55000';
    END IF;

    SELECT reservation.project_asset_account_id, reservation.native_chain_asset_id,
           reservation.amount, reservation.status
      INTO hold_account, hold_asset, hold_amount, hold_status
      FROM public.evm_sweep_fee_reservations AS reservation
     WHERE reservation.id = NEW.fee_reservation_id
       AND reservation.blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep fee settlement references no fee reservation'
            USING ERRCODE = '23503';
    END IF;
    -- A hold that has already gone terminal cannot acquire another leg's fee.
    IF hold_status <> 'active' THEN
        RAISE EXCEPTION 'EVM sweep fee settlement requires an active fee reservation'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.status INTO execution_status
      FROM public.evm_sweep_leg_executions AS execution
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.fee_reservation_id = NEW.fee_reservation_id;
    IF NOT FOUND OR execution_status NOT IN ('broadcast','settled') THEN
        RAISE EXCEPTION 'EVM sweep fee settlement requires a broadcast leg of its own hold'
            USING ERRCODE = '23514';
    END IF;

    -- A leg that cost nothing has no fee effect and so no posting to name
    -- (migration 27): the row records the zero it charged and nothing else.
    IF NEW.project_asset_posting_id IS NULL THEN
        IF NEW.amount <> 0 THEN
            RAISE EXCEPTION 'EVM sweep fee settlement without a posting must charge nothing'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT posting.direction, posting.project_asset_account_id,
               posting.chain_asset_id, posting.role, posting.amount
          INTO posting_direction, posting_account, posting_asset,
               posting_role, posting_amount
          FROM public.project_asset_postings AS posting
         WHERE posting.id = NEW.project_asset_posting_id;
        IF NOT FOUND OR
           posting_direction <> 'debit' OR
           posting_role <> 'network_fee' OR
           posting_account IS DISTINCT FROM hold_account OR
           posting_asset IS DISTINCT FROM hold_asset OR
           posting_amount IS DISTINCT FROM NEW.amount THEN
            RAISE EXCEPTION 'EVM sweep fee settlement requires the exact native-fee debit on its hold account'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    -- The aggregate ceiling. Each leg alone may be well within the hold while
    -- the pair exceeds it, and that is precisely the overspend to refuse.
    SELECT COALESCE(sum(settlement.amount), 0) INTO settled_total
      FROM public.evm_sweep_fee_settlements AS settlement
     WHERE settlement.fee_reservation_id = NEW.fee_reservation_id;
    -- Past the hold only with an incident naming this leg's share of the overrun.
    IF settled_total + NEW.amount > hold_amount AND NOT EXISTS (
        SELECT 1
          FROM public.project_asset_postings AS posting
          JOIN public.chain_effects AS effect ON effect.id = posting.chain_effect_id
          JOIN public.chain_events AS event
            ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
          JOIN public.treasury_incidents AS incident
            ON incident.chain_transaction_id = event.chain_transaction_id
           AND incident.blockchain_id = event.blockchain_id
         WHERE posting.id = NEW.project_asset_posting_id
           AND incident.chain_asset_id = hold_asset
           AND incident.kind = 'fee_hold_overrun'
           AND incident.amount = GREATEST(hold_amount - settled_total, 0) - NEW.amount
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee settlements exceed their reserved maximum'
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$function$;


CREATE OR REPLACE FUNCTION public.protect_evm_sweep_fee_reservation()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    locked_account UUID;
    settled_total NUMERIC;
    settled_count INTEGER;
    completing_count INTEGER;
    overrun_total NUMERIC;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep fee reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.native_chain_asset_id IS DISTINCT FROM OLD.native_chain_asset_id OR
       NEW.project_asset_account_id IS DISTINCT FROM OLD.project_asset_account_id OR
       NEW.native_plan_id IS DISTINCT FROM OLD.native_plan_id OR
       NEW.erc20_plan_id IS DISTINCT FROM OLD.erc20_plan_id OR
       NEW.plan_generation IS DISTINCT FROM OLD.plan_generation OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.reservation_token IS DISTINCT FROM OLD.reservation_token OR
       NEW.reserved_by IS DISTINCT FROM OLD.reserved_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep fee reservation identity and amount are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('released','consumed') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep fee reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'active EVM sweep fee reservations change only by release or settlement'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (
            OLD.status = 'active' AND NEW.status = 'released' AND
            NEW.release_reason_code IN (
                'session_cancelled','expired_without_inclusion',
                'preparation_attempts_exhausted','rejected_before_send',
                'gas_top_up_failed','nonce_consumed_elsewhere'
            ) AND
            NEW.released_by IS NOT NULL AND btrim(NEW.released_by) <> '' AND
            NEW.terminal_at IS NOT NULL
        ) OR (
            OLD.status = 'active' AND NEW.status = 'consumed' AND
            NEW.terminal_at IS NOT NULL
        )
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep fee reservation transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status = 'consumed' THEN
        SELECT COALESCE(sum(settlement.amount), 0), count(*)
          INTO settled_total, settled_count
          FROM public.evm_sweep_fee_settlements AS settlement
         WHERE settlement.fee_reservation_id = NEW.id;
        -- The completing posting must be one of this hold's own fee
        -- settlements, so a hold can never be closed against a stranger.
        SELECT count(*) INTO completing_count
          FROM public.evm_sweep_fee_settlements AS settlement
         WHERE settlement.fee_reservation_id = NEW.id
           AND settlement.project_asset_posting_id = NEW.settlement_posting_id;
        -- A hold closed without a posting was charged nothing: every leg on
        -- it settled at zero (migration 27). Otherwise the completing posting
        -- must be one of its own settlements, as before.
        -- Every overrun its settlements admitted, as the negative sum of their incidents.
        SELECT COALESCE(sum(incident.amount), 0) INTO overrun_total
          FROM public.evm_sweep_fee_settlements AS settlement
          JOIN public.project_asset_postings AS posting ON posting.id = settlement.project_asset_posting_id
          JOIN public.chain_effects AS effect ON effect.id = posting.chain_effect_id
          JOIN public.chain_events AS event
            ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
          JOIN public.treasury_incidents AS incident
            ON incident.chain_transaction_id = event.chain_transaction_id
           AND incident.blockchain_id = event.blockchain_id
         WHERE settlement.fee_reservation_id = NEW.id
           AND incident.chain_asset_id = NEW.native_chain_asset_id
           AND incident.kind = 'fee_hold_overrun';
        IF settled_count = 0 OR settled_total > NEW.amount - overrun_total OR (
               CASE WHEN NEW.settlement_posting_id IS NULL
                    THEN settled_total <> 0
                    ELSE completing_count <> 1
               END
           ) THEN
            RAISE EXCEPTION 'consumed EVM sweep fee reservation requires its own fee settlements within the reserved maximum'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT account.id
      INTO locked_account
      FROM public.project_asset_accounts AS account
     WHERE account.id = OLD.project_asset_account_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep fee reservation account disappeared'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$function$;


COMMIT;
