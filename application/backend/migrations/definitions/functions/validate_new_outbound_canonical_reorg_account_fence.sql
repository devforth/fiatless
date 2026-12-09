-- Rule: a reorg account fence belongs to an unresolved case, fences its frozen account, and owns that case's payout
--   hold.
-- Mechanism: row lock on the ledger account, before the insert.
-- Without it: a case could claim money it never spent, or leave its account unfenced.
CREATE OR REPLACE FUNCTION public.validate_new_outbound_canonical_reorg_account_fence() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    case_status text;
    case_withdrawal UUID;
    case_generation BIGINT;
    account_status text;
    account_reason text;
BEGIN
    SELECT reorg.status, reorg.withdrawal_id, intent.signing_generation
      INTO case_status, case_withdrawal, case_generation
      FROM public.outbound_canonical_reorg_cases reorg
      JOIN public.signed_transaction_intents intent
        ON intent.id = reorg.signed_transaction_intent_id
     WHERE reorg.id = NEW.case_id
       AND reorg.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'account fence requires an unresolved canonical reorg case'
            USING ERRCODE = '23514';
    END IF;

    SELECT account.status, account.status_reason_code
      INTO account_status, account_reason
      FROM public.ledger_accounts account
     WHERE account.id = NEW.ledger_account_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'frozen' OR account_reason IS DISTINCT FROM 'outbound_canonical_reorg' THEN
        RAISE EXCEPTION 'canonical reorg account fence requires its matching fail-closed frozen account'
            USING ERRCODE = '23514';
    END IF;

    -- The generation is the whole point. An earlier attempt's hold sits on the
    -- same account with the same purpose and was RELEASED without ever paying
    -- for this transaction; fencing against it would say this case owns money it
    -- never spent.
    IF NOT EXISTS (
        SELECT 1
          FROM public.withdrawal_reservations reservation
         WHERE reservation.withdrawal_id = case_withdrawal
           AND reservation.generation = case_generation
           AND reservation.ledger_account_id = NEW.ledger_account_id
           AND reservation.blockchain_id = NEW.blockchain_id
           AND reservation.chain_asset_id = NEW.chain_asset_id
           AND reservation.purpose = NEW.purpose
    ) THEN
        RAISE EXCEPTION 'canonical reorg account fence must own a withdrawal reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_outbound_canonical_reorg_account_fence() IS
    'Rule: a reorg account fence belongs to an unresolved case, fences its frozen account, and owns that case''s '
    'payout hold. Mechanism: row lock on the ledger account, before the insert. Without it: a case could claim '
    'money it never spent, or leave its account unfenced.';

REVOKE ALL ON FUNCTION public.validate_new_outbound_canonical_reorg_account_fence() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_outbound_canonical_reorg_account_fence() TO fiatless_runtime;

-- Rule: a reorg account fence belongs to an unresolved case, fences its frozen account, and owns that case's payout
--   hold.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_new_outbound_canonical_reorg_account_fence.
-- Without it: a case could claim money it never spent, or leave its account unfenced.
CREATE OR REPLACE TRIGGER outbound_canonical_reorg_account_fences_insert_guard BEFORE INSERT ON public.outbound_canonical_reorg_account_fences FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_canonical_reorg_account_fence();
COMMENT ON TRIGGER outbound_canonical_reorg_account_fences_insert_guard ON public.outbound_canonical_reorg_account_fences IS
    'Rule: a reorg account fence belongs to an unresolved case, fences its frozen account, and owns that case''s '
    'payout hold. Mechanism: row lock: BEFORE INSERT row trigger running '
    'validate_new_outbound_canonical_reorg_account_fence. Without it: a case could claim money it never spent, or '
    'leave its account unfenced.';
