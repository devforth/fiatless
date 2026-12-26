BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 241 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- From this version a payout is confirmed only once charged: its principal hold consumed by its debit, or released
-- because another transaction paid it, whose movements the ledger counts.
DO $refuse$
DECLARE
    uncharged bigint;
    example uuid;
BEGIN
    SELECT count(*), min(payout.id::text)::uuid
      INTO uncharged, example
      FROM public.withdrawals AS payout
     WHERE payout.kind = 'payout' AND payout.status = 'confirmed'
       AND NOT EXISTS (
           SELECT 1
             FROM public.withdrawal_reservations AS hold
            WHERE hold.withdrawal_id = payout.id AND hold.purpose = 'principal'
              AND (hold.status = 'consumed' OR hold.release_reason_code = 'paid_by_another_transaction'));
    IF uncharged > 0 THEN
        RAISE EXCEPTION '% payout(s) are confirmed and the ledger was never charged for them, % among them. Nothing was changed: find out how each was confirmed, record the version before this one with fiatless migrate force, then migrate again', uncharged, example
            USING ERRCODE = '55000';
    END IF;
END;
$refuse$;

-- The key says what a trigger read: the debit that consumes a hold is of the hold's own payout and account, so of its
-- network and asset too, and only a settlement debit names a payout.
ALTER TABLE public.withdrawal_reservations
    DROP CONSTRAINT fk_withdrawal_reservations_settlement_posting,
    ADD CONSTRAINT fk_withdrawal_reservations_settlement_posting
        FOREIGN KEY (settlement_posting_id, ledger_account_id, withdrawal_id)
        REFERENCES public.ledger_postings (id, ledger_account_id, withdrawal_id) ON DELETE RESTRICT;

COMMIT;
