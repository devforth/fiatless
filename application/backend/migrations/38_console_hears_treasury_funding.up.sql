BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 38 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 38 -- the console reads the treasury's XRPL reading (its reserve is the payout floor) and hears
-- treasury funding change: a gate opening, a catch-up refused, a reading that moved.
GRANT SELECT ON public.xrpl_account_reserves TO fiatless_admin;

-- A gate is written once; a refusal is renewed hourly, which changes nothing a page shows.
CREATE TRIGGER treasury_funding_gates_console_notify
    AFTER INSERT ON public.treasury_funding_gates
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER treasury_funding_refusals_console_notify
    AFTER INSERT ON public.treasury_funding_refusals
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

-- Every reading moves observed_ledger and observed_at; only the balance and the reserve are shown.
CREATE TRIGGER xrpl_account_reserves_console_notify
    AFTER INSERT ON public.xrpl_account_reserves
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER xrpl_account_reserves_console_notify_update
    AFTER UPDATE OF xrp_balance_drops, owner_count, reserve_base_drops, reserve_increment_drops
    ON public.xrpl_account_reserves
    FOR EACH ROW
    WHEN ((OLD.xrp_balance_drops, OLD.owner_count, OLD.reserve_base_drops, OLD.reserve_increment_drops)
          IS DISTINCT FROM
          (NEW.xrp_balance_drops, NEW.owner_count, NEW.reserve_base_drops, NEW.reserve_increment_drops))
    EXECUTE FUNCTION public.notify_console_change();

COMMIT;
