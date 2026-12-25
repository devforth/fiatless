-- Rule: a payout hold opens active, by the payout's live signing claim, on its active ledger account, the exact
--   principal or the native fee (a sweep holds no principal), within the confirmed balance.
-- Mechanism: row lock on the payout and the ledger account, before the insert.
-- Without it: a payout could spend money the ledger does not hold, or two holds overdraw one account.
CREATE OR REPLACE FUNCTION public.validate_new_withdrawal_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    account_status text;
    withdrawal_kind text;
    withdrawal_asset UUID;
    withdrawal_amount NUMERIC;
    asset_standard text;
    posted_balance NUMERIC;
    reserved_balance NUMERIC;
BEGIN
    IF NEW.status <> 'active' THEN
        RAISE EXCEPTION 'new withdrawal reservation must be active'
            USING ERRCODE = '23514';
    END IF;

    IF NOT public.withdrawal_lease_is_live(NEW.withdrawal_id, NEW.blockchain_id,
                                           NEW.withdrawal_fencing_token, NEW.reserved_by) THEN
        RAISE EXCEPTION 'withdrawal reservation was attempted by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT account.status
      INTO account_status
      FROM public.ledger_accounts AS account
     WHERE account.id = NEW.ledger_account_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'active' THEN
        RAISE EXCEPTION 'withdrawal reservation requires an active matching ledger account'
            USING ERRCODE = '23514';
    END IF;

    PERFORM public.validate_outbound_exact_asset_amount(
        NEW.chain_asset_id, NEW.blockchain_id, NEW.amount
    );

    IF NEW.purpose = 'principal' THEN
        SELECT kind, chain_asset_id, amount
          INTO withdrawal_kind, withdrawal_asset, withdrawal_amount
          FROM public.withdrawals
         WHERE id = NEW.withdrawal_id;
        -- A sweep's amount leaves a deposit address, not a ledger account: it holds only its fee.
        IF withdrawal_kind = 'sweep' THEN
            RAISE EXCEPTION 'a sweep holds no principal'
                USING ERRCODE = '23514', CONSTRAINT = 'sweep_holds_no_principal';
        END IF;
        IF NEW.chain_asset_id IS DISTINCT FROM withdrawal_asset OR
           NEW.amount IS DISTINCT FROM withdrawal_amount THEN
            RAISE EXCEPTION 'principal reservation must exactly match withdrawal asset and amount'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT standard
          INTO asset_standard
          FROM public.chain_assets
         WHERE id = NEW.chain_asset_id
           AND blockchain_id = NEW.blockchain_id;
        IF asset_standard IS DISTINCT FROM 'native' THEN
            RAISE EXCEPTION 'network-fee reservation must use the network native asset'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT COALESCE((SELECT balance.posted FROM public.ledger_account_balances AS balance
                      WHERE balance.ledger_account_id = NEW.ledger_account_id), 0)
      INTO posted_balance;
    SELECT COALESCE(SUM(hold.amount), 0)
      INTO reserved_balance
      FROM public.active_ledger_holds AS hold
     WHERE hold.ledger_account_id = NEW.ledger_account_id;
    IF posted_balance - reserved_balance < NEW.amount THEN
        RAISE EXCEPTION 'insufficient confirmed ledger balance for reservation'
            USING ERRCODE = '23514', CONSTRAINT = 'reservation_within_posted_balance';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_withdrawal_reservation() IS
    'Rule: a payout hold opens active, by the payout''s live signing claim, on its active ledger account, the exact'
    ' principal or the native fee (a sweep holds no principal), within the confirmed balance. Mechanism: row lock '
    'on the payout and the ledger account, before the insert. Without it: a payout could spend money the ledger '
    'does not hold, or two holds overdraw one account.';

REVOKE ALL ON FUNCTION public.validate_new_withdrawal_reservation() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_withdrawal_reservation() TO fiatless_runtime;

-- Rule: a payout hold opens active, by the payout's live signing claim, on its active ledger account, the exact
--   principal or the native fee (a sweep holds no principal), within the confirmed balance.
-- Mechanism: row lock: BEFORE INSERT row trigger running validate_new_withdrawal_reservation.
-- Without it: a payout could spend money the ledger does not hold, or two holds overdraw one account.
CREATE OR REPLACE TRIGGER withdrawal_reservations_insert_guard BEFORE INSERT ON public.withdrawal_reservations FOR EACH ROW EXECUTE FUNCTION public.validate_new_withdrawal_reservation();
COMMENT ON TRIGGER withdrawal_reservations_insert_guard ON public.withdrawal_reservations IS
    'Rule: a payout hold opens active, by the payout''s live signing claim, on its active ledger account, the exact'
    ' principal or the native fee (a sweep holds no principal), within the confirmed balance. Mechanism: row lock: '
    'BEFORE INSERT row trigger running validate_new_withdrawal_reservation. Without it: a payout could spend money '
    'the ledger does not hold, or two holds overdraw one account.';
