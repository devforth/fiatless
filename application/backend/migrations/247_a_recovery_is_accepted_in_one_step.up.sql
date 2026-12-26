BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 247 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- recovery-accept decides every transfer and every index itself. An open recovery loses nothing by it: a transfer
-- recorded so far has its treasury incident, a matched payout is linked to its transaction, and a floor raised the
-- counter.
DROP TABLE public.recovery_outflow_decisions;
DROP TABLE public.recovery_index_floors;

-- The accept sends a payout the old database had attempted back to approval.
ALTER TABLE public.withdrawals
    DROP CONSTRAINT ck_withdrawals_approval,
    ADD CONSTRAINT ck_withdrawals_approval CHECK (
        (approval_reason IS NULL OR (kind = 'payout' AND btrim(approval_reason) <> ''))
        AND (
            status <> 'needs_approval'
            OR (
                approval_reason IS NOT NULL
                AND chain_transaction_id IS NULL
                AND tx_hash IS NULL
                AND broadcast_at IS NULL
            )
        )
        AND (
            (approved_by IS NULL AND approved_at IS NULL)
            OR (
                approved_by IS NOT NULL
                AND approved_at IS NOT NULL
                AND approval_reason IS NOT NULL
                AND btrim(approved_by) <> ''
                AND approved_at >= created_at
                AND status <> 'needs_approval'
            )
        )
    );

COMMIT;
