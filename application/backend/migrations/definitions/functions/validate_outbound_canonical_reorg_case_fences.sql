-- Rule: an unresolved reorg case keeps its signed intent and fences every account its holds use, and a resolved one
--   thaws only the accounts it alone froze.
-- Mechanism: re-check only, deferred to commit.
-- Without it: a reorg's accounts could be spent while it is open, or stay frozen after it closes.
CREATE OR REPLACE FUNCTION public.validate_outbound_canonical_reorg_case_fences() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    current_status text;
    case_generation BIGINT;
BEGIN
    SELECT status INTO current_status
      FROM public.outbound_canonical_reorg_cases
     WHERE id = NEW.id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    SELECT intent.signing_generation INTO case_generation
      FROM public.signed_transaction_intents intent
     WHERE intent.id = NEW.signed_transaction_intent_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'canonical reorg case lost the signed intent it names'
            USING ERRCODE = '55000';
    END IF;

    IF current_status <> 'resolved' AND EXISTS (
        SELECT 1 FROM public.withdrawals withdrawal WHERE withdrawal.id = NEW.withdrawal_id AND withdrawal.kind = 'payout'
    ) THEN
        IF NOT EXISTS (
            SELECT 1
              FROM public.outbound_canonical_reorg_account_fences fence
             WHERE fence.case_id = NEW.id
        ) OR EXISTS (
            SELECT 1
              FROM public.withdrawal_reservations reservation
             WHERE reservation.withdrawal_id = NEW.withdrawal_id
               AND reservation.generation = case_generation
               AND NOT EXISTS (
                   SELECT 1
                     FROM public.outbound_canonical_reorg_account_fences fence
                    WHERE fence.case_id = NEW.id
                      AND fence.ledger_account_id = reservation.ledger_account_id
                      AND fence.purpose = reservation.purpose
               )
        ) THEN
            RAISE EXCEPTION 'unresolved canonical reorg case must fence every reservation account'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.outbound_canonical_reorg_account_fences fence
          JOIN public.ledger_accounts account ON account.id = fence.ledger_account_id
         WHERE fence.case_id = NEW.id
           AND public.reorg_case_fences_account(fence.ledger_account_id)
           AND (account.status <> 'frozen' OR account.status_reason_code IS DISTINCT FROM 'outbound_canonical_reorg')
    ) THEN
        RAISE EXCEPTION 'canonical reorg case account ownership and frozen state diverged'
            USING ERRCODE = '55000';
    END IF;

    -- A freeze no open case owns would stop the network for good.
    IF current_status = 'resolved' AND EXISTS (
        SELECT 1
          FROM public.outbound_canonical_reorg_account_fences fence
          JOIN public.ledger_accounts account ON account.id = fence.ledger_account_id
         WHERE fence.case_id = NEW.id
           AND account.status = 'frozen'
           AND account.status_reason_code = 'outbound_canonical_reorg'
           AND NOT public.reorg_case_fences_account(fence.ledger_account_id)
    ) THEN
        RAISE EXCEPTION 'a resolved canonical reorg case must thaw the accounts only it froze'
            USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.validate_outbound_canonical_reorg_case_fences() IS
    'Rule: an unresolved reorg case keeps its signed intent and fences every account its holds use, and a resolved '
    'one thaws only the accounts it alone froze. Mechanism: re-check only, deferred to commit. Without it: a '
    'reorg''s accounts could be spent while it is open, or stay frozen after it closes.';

REVOKE ALL ON FUNCTION public.validate_outbound_canonical_reorg_case_fences() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_outbound_canonical_reorg_case_fences() TO fiatless_runtime;

-- Rule: an unresolved reorg case keeps its signed intent and fences every account its holds use, and a resolved one
--   thaws only the accounts it alone froze.
-- Mechanism: re-check only: AFTER INSERT or UPDATE row trigger, deferred to commit, running
--   validate_outbound_canonical_reorg_case_fences.
-- Without it: a reorg's accounts could be spent while it is open, or stay frozen after it closes.
DROP TRIGGER IF EXISTS outbound_canonical_reorg_cases_fence_guard ON public.outbound_canonical_reorg_cases;
CREATE CONSTRAINT TRIGGER outbound_canonical_reorg_cases_fence_guard AFTER INSERT OR UPDATE ON public.outbound_canonical_reorg_cases DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_outbound_canonical_reorg_case_fences();
COMMENT ON TRIGGER outbound_canonical_reorg_cases_fence_guard ON public.outbound_canonical_reorg_cases IS
    'Rule: an unresolved reorg case keeps its signed intent and fences every account its holds use, and a resolved '
    'one thaws only the accounts it alone froze. Mechanism: re-check only: AFTER INSERT or UPDATE row trigger, '
    'deferred to commit, running validate_outbound_canonical_reorg_case_fences. Without it: a reorg''s accounts '
    'could be spent while it is open, or stay frozen after it closes.';
