BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 233 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Every table the case tables name by key, locked first. The checkpoint holds back each writer of a block and the
-- confirmation worker; what follows is a payout's order. A transaction that takes them in another order may deadlock
-- with this one: fiatless migrate runs a file that loses a deadlock again.
LOCK TABLE public.chain_sync_checkpoints, public.blockchains, public.chain_blocks, public.chain_transactions,
    public.withdrawals, public.ledger_accounts, public.ledger_postings, public.signed_transaction_intents,
    public.audit_events, public.outbound_canonical_reorg_cases, public.outbound_canonical_reorg_account_fences,
    public.outbound_canonical_reorg_posting_links
    IN ACCESS EXCLUSIVE MODE;

DO $refuse$
DECLARE
    held bigint;
BEGIN
    SELECT count(*) INTO held FROM public.ledger_accounts WHERE status <> 'active';
    IF held > 0 THEN
        RAISE EXCEPTION '% ledger account(s) are frozen, and no code of the gateway freezes or thaws one. Nothing was changed: find out who froze them and why, set them active again, record the version before this one with fiatless migrate force, then migrate again', held
            USING ERRCODE = '55000';
    END IF;
END;
$refuse$;

-- An upgraded database runs its old functions until the definitions are applied, and one of these reads the case tables
-- on every write of a ledger account. Their triggers go with them. A new database has none of them yet.
DROP FUNCTION IF EXISTS public.protect_outbound_canonical_reorg_case() CASCADE;
DROP FUNCTION IF EXISTS public.validate_new_outbound_canonical_reorg_case() CASCADE;
DROP FUNCTION IF EXISTS public.validate_new_outbound_canonical_reorg_account_fence() CASCADE;
DROP FUNCTION IF EXISTS public.validate_new_outbound_canonical_reorg_posting_link() CASCADE;
DROP FUNCTION IF EXISTS public.validate_outbound_canonical_reorg_account_state() CASCADE;
DROP FUNCTION IF EXISTS public.validate_outbound_canonical_reorg_case_fences() CASCADE;
DROP FUNCTION IF EXISTS public.reorg_case_fences_account(uuid);

-- Migration 229 let no open case through, and nothing opened one since: what goes is history, and its audit events stay.
DROP TABLE public.outbound_canonical_reorg_posting_links;
DROP TABLE public.outbound_canonical_reorg_account_fences;
DROP TABLE public.outbound_canonical_reorg_cases;

ALTER TABLE public.ledger_accounts
    DROP CONSTRAINT ck_ledger_accounts_status,
    ADD CONSTRAINT ck_ledger_accounts_status CHECK (status = 'active');

-- Read only while a payout is handed back, so no stored row needs it.
DELETE FROM public.withdrawal_refund_codes WHERE code = 'ledger_account_frozen';

COMMIT;
