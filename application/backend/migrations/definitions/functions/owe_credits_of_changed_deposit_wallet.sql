-- Rule: unswept_deposit_credits follows a deposit wallet that appears, goes or changes.
-- Mechanism: kept total, per row on deposit_wallets. It runs with JIT and sequential scans off
--   (definitions/README.md, Planner settings).
-- Without it: credits of a deposit wallet that changed would be swept by its old state.
CREATE OR REPLACE FUNCTION public.owe_credits_of_changed_deposit_wallet() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        DELETE FROM public.unswept_deposit_credits AS credit WHERE credit.deposit_wallet_id = OLD.id;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        PERFORM public.refresh_unswept_deposit_credits(ARRAY(
            SELECT credit.id
              FROM (SELECT credit.id, credit.created_at FROM public.chain_effects AS credit
                     WHERE credit.wallet_id = NEW.wallet_id
                    OFFSET 0) AS credit
             WHERE credit.created_at > now() - interval '7 days'));
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.owe_credits_of_changed_deposit_wallet() IS
    'Rule: unswept_deposit_credits follows a deposit wallet that appears, goes or changes. Mechanism: kept total, '
    'per row on deposit_wallets. It runs with JIT and sequential scans off (definitions/README.md, Planner '
    'settings). Without it: credits of a deposit wallet that changed would be swept by its old state.';

REVOKE ALL ON FUNCTION public.owe_credits_of_changed_deposit_wallet() FROM PUBLIC;

-- Rule: unswept_deposit_credits follows a deposit wallet that appears, goes or changes.
-- Mechanism: kept total: AFTER INSERT or DELETE row trigger running owe_credits_of_changed_deposit_wallet.
-- Without it: credits of a deposit wallet that changed would be swept by its old state.
CREATE OR REPLACE TRIGGER deposit_wallets_owe_deposit_credits AFTER INSERT OR DELETE ON public.deposit_wallets FOR EACH ROW EXECUTE FUNCTION public.owe_credits_of_changed_deposit_wallet();
COMMENT ON TRIGGER deposit_wallets_owe_deposit_credits ON public.deposit_wallets IS
    'Rule: unswept_deposit_credits follows a deposit wallet that appears, goes or changes. Mechanism: kept total: '
    'AFTER INSERT or DELETE row trigger running owe_credits_of_changed_deposit_wallet. Without it: credits of a '
    'deposit wallet that changed would be swept by its old state.';

-- Rule: unswept_deposit_credits follows a deposit wallet that appears, goes or changes.
-- Mechanism: kept total: AFTER UPDATE OF wallet_id row trigger, when ((old.wallet_id IS DISTINCT FROM
--   new.wallet_id)), running owe_credits_of_changed_deposit_wallet.
-- Without it: credits of a deposit wallet that changed would be swept by its old state.
CREATE OR REPLACE TRIGGER deposit_wallets_owe_relinked_deposit_credits AFTER UPDATE OF wallet_id ON public.deposit_wallets FOR EACH ROW WHEN ((old.wallet_id IS DISTINCT FROM new.wallet_id)) EXECUTE FUNCTION public.owe_credits_of_changed_deposit_wallet();
COMMENT ON TRIGGER deposit_wallets_owe_relinked_deposit_credits ON public.deposit_wallets IS
    'Rule: unswept_deposit_credits follows a deposit wallet that appears, goes or changes. Mechanism: kept total: '
    'AFTER UPDATE OF wallet_id row trigger, when ((old.wallet_id IS DISTINCT FROM new.wallet_id)), running '
    'owe_credits_of_changed_deposit_wallet. Without it: credits of a deposit wallet that changed would be swept by '
    'its old state.';
