-- Rule: the runtime changes the payout approval's mode and limits only to what a person's console decision of the
--   last few minutes records, newer than the settings' last change, and names that person; the change's time is the
--   database's.
-- Mechanism: re-check only, before the update; only the console writes admin_console audit rows. A migration's or a
--   repair's own write, as the schema owner, is its own.
-- Without it: a writer with the runtime's password could turn the approval off, or raise its limits, with no person
--   deciding it.
CREATE OR REPLACE FUNCTION public.protect_payout_approval_settings() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF current_user <> 'fiatless_runtime' THEN
        RETURN NEW;
    END IF;
    NEW.changed_at := clock_timestamp();
    IF NOT EXISTS (
           SELECT 1
             FROM public.audit_events AS decision
            WHERE decision.target_type = 'payout_approval' AND decision.target_id = 'install'
              AND decision.action = 'admin_console.payout_approval.configure' AND decision.actor_type = 'admin_user'
              AND decision.actor_id = NEW.changed_by
              AND decision.occurred_at > GREATEST(OLD.changed_at, NEW.changed_at - interval '5 minutes')
              AND decision.after_state ->> 'mode' = NEW.mode
              -- Each value as the decision recorded it, a number or its text; any other is no decision of these.
              AND NOT EXISTS (
                  SELECT 1
                    FROM (VALUES ('destination_24h_usd', NEW.destination_24h_usd),
                                 ('install_hour_usd', NEW.install_hour_usd),
                                 ('install_day_usd', NEW.install_day_usd),
                                 ('install_hour_payouts', NEW.install_hour_payouts::numeric),
                                 ('install_day_payouts', NEW.install_day_payouts::numeric),
                                 ('new_destinations_24h_usd', NEW.new_destinations_24h_usd),
                                 ('known_after_days', NEW.known_after_days::numeric)) AS saved (field, value)
                   WHERE CASE WHEN pg_input_is_valid(decision.after_state ->> saved.field, 'numeric')
                              THEN (decision.after_state ->> saved.field)::numeric END IS DISTINCT FROM saved.value)) THEN
        RAISE EXCEPTION 'the payout approval changes only as a person''s console decision of the last few minutes records it'
            USING ERRCODE = '42501';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_payout_approval_settings() IS
    'Rule: the runtime changes the payout approval''s mode and limits only to what a person''s console decision of '
    'the last few minutes records, newer than the settings'' last change, and names that person; the change''s time '
    'is the database''s. Mechanism: re-check only, before the update; only the console writes admin_console audit '
    'rows. A migration''s or a repair''s own write, as the schema owner, is its own. Without it: a writer with the '
    'runtime''s password could turn the approval off, or raise its limits, with no person deciding it.';

REVOKE ALL ON FUNCTION public.protect_payout_approval_settings() FROM PUBLIC;

-- Rule: the runtime changes the payout approval's mode and limits only to what a person's console decision of the
--   last few minutes records, newer than the settings' last change, and names that person; the change's time is the
--   database's.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_payout_approval_settings.
-- Without it: a writer with the runtime's password could turn the approval off, or raise its limits, with no person
--   deciding it.
CREATE OR REPLACE TRIGGER payout_approval_settings_change_guard BEFORE UPDATE ON public.payout_approval_settings FOR EACH ROW EXECUTE FUNCTION public.protect_payout_approval_settings();
COMMENT ON TRIGGER payout_approval_settings_change_guard ON public.payout_approval_settings IS
    'Rule: the runtime changes the payout approval''s mode and limits only to what a person''s console decision of '
    'the last few minutes records, newer than the settings'' last change, and names that person; the change''s time '
    'is the database''s. Mechanism: re-check only: BEFORE UPDATE row trigger running '
    'protect_payout_approval_settings. Without it: a writer with the runtime''s password could turn the approval '
    'off, or raise its limits, with no person deciding it.';
