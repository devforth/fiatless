-- Rule: a payout's settlement posting debits what its one confirmed transaction did: the principal it delivered, the
--   fee this system's signer paid, or the rent it charged for an account this system funded, each against the consumed
--   hold of its purpose.
-- Mechanism: re-check only, deferred to commit: reads the payout, its transaction, its hold, the network's family and
--   signer once. Who paid a fee is each family's own answer, in one CASE: the named dispatch point of this check.
-- Without it: a payout could debit more than it held, a transfer the chain never made, or a fee another sender paid.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_settlement_posting(posting public.ledger_postings) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    fact record;
    outcome boolean;
BEGIN
    -- A hold names a posting only once consumed (its CHECK), of its own account and payout (its key), one hold each.
    SELECT withdrawal.amount, withdrawal.chain_asset_id, withdrawal.status, withdrawal.failure_code,
           spend.id AS spend_id, spend.state, spend.fee, spend.succeeded, spend.sender_address AS sender,
           asset.standard, asset.amount_model,
           identity.namespace, signer.main_address AS signer,
           hold.purpose AS held_for, hold.amount AS held, hold.release_reason_code AS held_code
      INTO fact
      FROM public.withdrawals AS withdrawal
      JOIN public.chain_transactions AS spend
        ON spend.id = withdrawal.chain_transaction_id
       AND spend.blockchain_id = withdrawal.blockchain_id
      JOIN public.chain_assets AS asset
        ON asset.id = posting.chain_asset_id
       AND asset.blockchain_id = withdrawal.blockchain_id
      LEFT JOIN public.chain_runtime_identities AS identity
        ON identity.blockchain_id = withdrawal.blockchain_id
      LEFT JOIN public.chain_signer_bindings AS signer
        ON signer.blockchain_id = withdrawal.blockchain_id
      LEFT JOIN public.withdrawal_reservations AS hold
        ON hold.settlement_posting_id = posting.id
     WHERE withdrawal.id = posting.withdrawal_id
       AND withdrawal.blockchain_id = posting.blockchain_id;
    IF NOT FOUND OR fact.state <> 'confirmed' OR posting.direction <> 'debit' THEN
        RAISE EXCEPTION 'withdrawal settlement requires one confirmed chain transaction debit'
            USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM public.ledger_chain_transaction_roles AS visibility
         WHERE visibility.chain_transaction_id = fact.spend_id
           AND visibility.blockchain_id = posting.blockchain_id
           AND visibility.role = 'withdrawal'
    ) THEN
        RAISE EXCEPTION 'withdrawal settlement requires transaction visibility with the withdrawal role'
            USING ERRCODE = '23514';
    END IF;
    IF fact.namespace IS NULL THEN
        RAISE EXCEPTION 'withdrawal settlement requires a canonical runtime identity'
            USING ERRCODE = '23514';
    END IF;
    IF posting.role <> 'principal' AND (fact.standard <> 'native' OR fact.amount_model <> 'atomic_integer') THEN
        RAISE EXCEPTION 'withdrawal % settlement must use the network native asset', posting.role
            USING ERRCODE = '23514';
    END IF;

    CASE posting.role
    WHEN 'principal' THEN
        IF fact.status <> 'confirmed' OR
           posting.chain_asset_id IS DISTINCT FROM fact.chain_asset_id OR
           posting.amount IS DISTINCT FROM fact.amount THEN
            RAISE EXCEPTION 'withdrawal principal settlement must match one confirmed withdrawal asset and amount exactly'
                USING ERRCODE = '23514';
        END IF;
        IF fact.namespace = 'eip155' AND
           (fact.succeeded AND lower(fact.sender) = lower(fact.signer) AND
            fact.standard IN ('native', 'evm_erc20')) IS NOT TRUE THEN
            RAISE EXCEPTION 'EVM principal settlement requires a successful bound-signer transaction'
                USING ERRCODE = '23514';
        END IF;
        IF public.withdrawal_transfer_delivered(posting.withdrawal_id, fact.spend_id) IS NOT TRUE THEN
            RAISE EXCEPTION 'principal settlement requires exact canonical paired transfer effects'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'network_fee' THEN
        -- FALSE also for a success that moved nothing: its fee posts beside a failed payout.
        outcome := public.withdrawal_transaction_outcome(posting.withdrawal_id, fact.spend_id);
        -- Only EVM folds case. A family not named here, or a missing address, proves nothing.
        IF (CASE fact.namespace
            WHEN 'eip155' THEN lower(fact.sender) = lower(fact.signer)
            WHEN 'tron' THEN fact.sender = fact.signer
            WHEN 'solana' THEN fact.sender = fact.signer
            WHEN 'xrpl' THEN fact.sender = fact.signer
            WHEN 'bip122' THEN public.bitcoin_withdrawal_fee_sender_proved(
                posting.withdrawal_id, posting.blockchain_id, fact.spend_id, fact.signer)
            END) IS NOT TRUE OR
           ((fact.status = 'confirmed' AND outcome) OR
            (fact.status = 'failed' AND fact.failure_code = 'protocol_execution_failed' AND NOT outcome)
           ) IS NOT TRUE THEN
            RAISE EXCEPTION 'fee settlement requires a bound-signer confirmed or protocol-failed receipt'
                USING ERRCODE = '23514';
        END IF;
        IF posting.amount IS DISTINCT FROM fact.fee THEN
            RAISE EXCEPTION 'withdrawal network-fee posting must equal the linked confirmed transaction fee'
                USING ERRCODE = '23514';
        END IF;
    WHEN 'rent' THEN
        IF fact.status <> 'confirmed' OR fact.succeeded IS NOT TRUE THEN
            RAISE EXCEPTION 'rent settlement requires a confirmed successful withdrawal'
                USING ERRCODE = '23514';
        END IF;
        -- The landed intent funded the account, or, where a restore lost it, a recovery matched the payout to it.
        IF NOT EXISTS (
            SELECT 1
              FROM public.signed_transaction_intents AS funded
              JOIN public.chain_transactions AS landed
                ON landed.id = fact.spend_id
               AND landed.blockchain_id = funded.blockchain_id
               AND landed.tx_hash = funded.tx_hash
             WHERE funded.withdrawal_id = posting.withdrawal_id
               AND funded.blockchain_id = posting.blockchain_id
               AND funded.solana_rent_lamports > 0
        ) AND NOT EXISTS (
            SELECT 1
              FROM public.recovery_outflow_decisions AS decision
             WHERE decision.withdrawal_id = posting.withdrawal_id
               AND decision.chain_transaction_id = fact.spend_id
               AND decision.decision = 'payout'
        ) THEN
            RAISE EXCEPTION 'rent settlement requires the landed intent that funded the account'
                USING ERRCODE = '23514';
        END IF;
        IF posting.amount IS DISTINCT FROM public.withdrawal_rent_charged(posting.withdrawal_id, fact.spend_id) THEN
            RAISE EXCEPTION 'rent settlement requires the landed transaction to have paid the rent'
                USING ERRCODE = '23514';
        END IF;
    END CASE;

    -- A fee or rent the chain charged past its hold is posted whole: Go names the overrun in an incident. Rent below
    -- its hold says so on the hold.
    IF (CASE posting.role
        WHEN 'principal' THEN fact.held_for = 'principal' AND fact.held = posting.amount
        WHEN 'network_fee' THEN fact.held_for = 'network_fee'
        WHEN 'rent' THEN fact.held_for = 'account_rent' AND
                         (fact.held > posting.amount) = (fact.held_code IS NOT NULL)
        END) IS NOT TRUE THEN
        RAISE EXCEPTION 'withdrawal settlement posting requires one matching consumed reservation'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

COMMENT ON FUNCTION public.validate_withdrawal_settlement_posting(posting public.ledger_postings) IS
    'Rule: a payout''s settlement posting debits what its one confirmed transaction did: the principal it delivered, '
    'the fee this system''s signer paid, or the rent it charged for an account this system funded, each against the '
    'consumed hold of its purpose. Mechanism: re-check only, deferred to commit: reads the payout, its transaction, '
    'its hold, the network''s family and signer once. Who paid a fee is each family''s own answer, in one CASE: the '
    'named dispatch point of this check. Without it: a payout could debit more than it held, a transfer the chain '
    'never made, or a fee another sender paid.';

REVOKE ALL ON FUNCTION public.validate_withdrawal_settlement_posting(posting public.ledger_postings) FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_withdrawal_settlement_posting(posting public.ledger_postings) TO fiatless_runtime;
