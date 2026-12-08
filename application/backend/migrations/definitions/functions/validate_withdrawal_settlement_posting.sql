-- Rule: a payout settles by debits only, against its one confirmed transaction that holds the withdrawal role, on a
--   network with a runtime identity, each posting by its role's own proof and against one consumed hold of its
--   purpose.
-- Mechanism: re-check only, deferred to commit: reads the payout, its transaction, the network's family and signer
--   once, hands the role's proof to its function, then finds the consumed reservation.
-- Without it: a payout could post more than it held, post twice, or post a transfer the chain never confirmed.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_settlement_posting(posting public.ledger_postings) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    payout_amount numeric;
    payout_asset uuid;
    spend_id uuid;
    payout_status text;
    payout_failure_code text;
    asset_standard text;
    spend_fee numeric;
    spend_raw_fee text;
    spend_state text;
    spend_succeeded boolean;
    spend_sender text;
    network_namespace text;
    signer_address text;
    expected_purpose text;
BEGIN
    SELECT withdrawal.amount,
           withdrawal.chain_asset_id,
           withdrawal.chain_transaction_id,
           withdrawal.status,
           withdrawal.failure_code,
           asset.standard,
           spend.fee,
           spend.raw_fee,
           spend.state,
           spend.succeeded,
           spend.sender_address,
           identity.namespace,
           signer.main_address
      INTO payout_amount,
           payout_asset,
           spend_id,
           payout_status,
           payout_failure_code,
           asset_standard,
           spend_fee,
           spend_raw_fee,
           spend_state,
           spend_succeeded,
           spend_sender,
           network_namespace,
           signer_address
      FROM public.withdrawals AS withdrawal
      JOIN public.chain_transactions AS spend
        ON spend.id = withdrawal.chain_transaction_id
       AND spend.blockchain_id = withdrawal.blockchain_id
      JOIN public.chain_assets AS asset
        ON asset.id = withdrawal.chain_asset_id
       AND asset.blockchain_id = withdrawal.blockchain_id
      LEFT JOIN public.chain_runtime_identities AS identity
        ON identity.blockchain_id = withdrawal.blockchain_id
      LEFT JOIN public.chain_signer_bindings AS signer
        ON signer.blockchain_id = withdrawal.blockchain_id
     WHERE withdrawal.id = posting.withdrawal_id
       AND withdrawal.blockchain_id = posting.blockchain_id;
    IF NOT FOUND OR spend_state <> 'confirmed' OR posting.direction <> 'debit' THEN
        RAISE EXCEPTION 'withdrawal settlement requires one confirmed chain transaction debit'
            USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM public.ledger_chain_transaction_roles AS visibility
         WHERE visibility.chain_transaction_id = spend_id
           AND visibility.blockchain_id = posting.blockchain_id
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

    CASE posting.role
    WHEN 'principal' THEN
        expected_purpose := 'principal';
        PERFORM public.validate_withdrawal_principal_posting(posting, payout_status, payout_asset, payout_amount,
            spend_id, spend_succeeded, spend_sender, network_namespace, signer_address, asset_standard);
    WHEN 'network_fee' THEN
        expected_purpose := 'network_fee';
        PERFORM public.validate_withdrawal_fee_posting(posting, payout_status, payout_failure_code, spend_id,
            spend_fee, spend_raw_fee, spend_sender, network_namespace, signer_address);
    WHEN 'rent' THEN
        expected_purpose := 'account_rent';
        PERFORM public.validate_withdrawal_rent_posting(posting, payout_status, spend_id, spend_succeeded);
    ELSE
        RAISE EXCEPTION 'unsupported withdrawal settlement posting role %', posting.role
            USING ERRCODE = '23514';
    END CASE;

    IF NOT EXISTS (
        SELECT 1
          FROM public.withdrawal_reservations AS reservation
         WHERE reservation.settlement_posting_id = posting.id
           AND reservation.status = 'consumed'
           AND reservation.withdrawal_id = posting.withdrawal_id
           AND reservation.ledger_account_id = posting.ledger_account_id
           AND reservation.blockchain_id = posting.blockchain_id
           AND reservation.chain_asset_id = posting.chain_asset_id
           AND reservation.purpose = expected_purpose
           AND (
               (expected_purpose = 'principal' AND reservation.amount = posting.amount) OR
               (expected_purpose = 'network_fee' AND (reservation.amount >= posting.amount OR EXISTS (
                   SELECT 1
                     FROM public.treasury_incidents AS incident
                    WHERE incident.chain_transaction_id = spend_id
                      AND incident.blockchain_id = posting.blockchain_id
                      AND incident.chain_asset_id = posting.chain_asset_id
                      AND incident.kind = 'fee_hold_overrun'
                      AND incident.amount = reservation.amount - posting.amount))) OR
               -- Rent posts what the landed transaction charged: the hold, less only where the hold names
               -- that the rest went unspent, more only beside the incident naming the overrun.
               (expected_purpose = 'account_rent' AND (
                   (reservation.amount = posting.amount AND reservation.release_reason_code IS NULL) OR
                   (reservation.amount > posting.amount AND
                    reservation.release_reason_code = 'rent_partially_charged') OR
                   (reservation.amount < posting.amount AND reservation.release_reason_code IS NULL AND EXISTS (
                       SELECT 1
                         FROM public.treasury_incidents AS incident
                        WHERE incident.chain_transaction_id = spend_id
                          AND incident.blockchain_id = posting.blockchain_id
                          AND incident.chain_asset_id = posting.chain_asset_id
                          AND incident.kind = 'rent_hold_overrun'
                          AND incident.amount = reservation.amount - posting.amount))))
           )
    ) THEN
        RAISE EXCEPTION 'withdrawal settlement posting requires one matching consumed reservation'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

COMMENT ON FUNCTION public.validate_withdrawal_settlement_posting(posting public.ledger_postings) IS
    'Rule: a payout settles by debits only, against its one confirmed transaction that holds the withdrawal role, '
    'on a network with a runtime identity, each posting by its role''s own proof and against one consumed hold of '
    'its purpose. Mechanism: re-check only, deferred to commit: reads the payout, its transaction, the network''s '
    'family and signer once, hands the role''s proof to its function, then finds the consumed reservation. Without '
    'it: a payout could post more than it held, post twice, or post a transfer the chain never confirmed.';

REVOKE ALL ON FUNCTION public.validate_withdrawal_settlement_posting(posting public.ledger_postings) FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_withdrawal_settlement_posting(posting public.ledger_postings) TO fiatless_runtime;
