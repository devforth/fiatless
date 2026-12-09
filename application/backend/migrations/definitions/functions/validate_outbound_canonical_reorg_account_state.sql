-- Rule: an account an unresolved reorg case owns stays frozen, and a reorg freeze has an owning case.
-- Mechanism: re-check only, deferred to commit.
-- Without it: an account a reorg is compensating could be spent from, or frozen forever.
CREATE OR REPLACE FUNCTION public.validate_outbound_canonical_reorg_account_state() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    current_status text;
    current_reason text;
    owned BOOLEAN;
BEGIN
    SELECT status, status_reason_code
      INTO current_status, current_reason
      FROM public.ledger_accounts
     WHERE id = NEW.id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    owned := public.reorg_case_fences_account(NEW.id);
    IF owned AND (current_status <> 'frozen' OR current_reason IS DISTINCT FROM 'outbound_canonical_reorg') THEN
        RAISE EXCEPTION 'account with an unresolved canonical reorg owner must remain fail-closed frozen'
            USING ERRCODE = '55000';
    END IF;
    IF current_status = 'frozen' AND current_reason = 'outbound_canonical_reorg' AND NOT owned THEN
        RAISE EXCEPTION 'canonical reorg account freeze requires an unresolved ownership link'
            USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.validate_outbound_canonical_reorg_account_state() IS
    'Rule: an account an unresolved reorg case owns stays frozen, and a reorg freeze has an owning case. Mechanism:'
    ' re-check only, deferred to commit. Without it: an account a reorg is compensating could be spent from, or '
    'frozen forever.';

REVOKE ALL ON FUNCTION public.validate_outbound_canonical_reorg_account_state() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_outbound_canonical_reorg_account_state() TO fiatless_runtime;

-- Rule: an account an unresolved reorg case owns stays frozen, and a reorg freeze has an owning case.
-- Mechanism: re-check only: AFTER INSERT or UPDATE row trigger, deferred to commit, running
--   validate_outbound_canonical_reorg_account_state.
-- Without it: an account a reorg is compensating could be spent from, or frozen forever.
DROP TRIGGER IF EXISTS ledger_accounts_canonical_reorg_fence_guard ON public.ledger_accounts;
CREATE CONSTRAINT TRIGGER ledger_accounts_canonical_reorg_fence_guard AFTER INSERT OR UPDATE ON public.ledger_accounts DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.validate_outbound_canonical_reorg_account_state();
COMMENT ON TRIGGER ledger_accounts_canonical_reorg_fence_guard ON public.ledger_accounts IS
    'Rule: an account an unresolved reorg case owns stays frozen, and a reorg freeze has an owning case. Mechanism:'
    ' re-check only: AFTER INSERT or UPDATE row trigger, deferred to commit, running '
    'validate_outbound_canonical_reorg_account_state. Without it: an account a reorg is compensating could be spent'
    ' from, or frozen forever.';
