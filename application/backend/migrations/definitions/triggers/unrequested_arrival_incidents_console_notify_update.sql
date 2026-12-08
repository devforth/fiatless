-- Rule: an update of unrequested_arrival_incidents reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF amount, status, closed_at, decided_by, decision_reason row trigger, when
--   ((OLD.amount, OLD.status, OLD.closed_at, OLD.decided_by, OLD.decision_reason) IS DISTINCT FROM (NEW.amount,
--   NEW.status, NEW.closed_at, NEW.decided_by, NEW.decision_reason)), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER unrequested_arrival_incidents_console_notify_update
    AFTER UPDATE OF amount, status, closed_at, decided_by, decision_reason
    ON public.unrequested_arrival_incidents
    FOR EACH ROW
    WHEN ((OLD.amount, OLD.status, OLD.closed_at, OLD.decided_by, OLD.decision_reason)
          IS DISTINCT FROM
          (NEW.amount, NEW.status, NEW.closed_at, NEW.decided_by, NEW.decision_reason))
    EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER unrequested_arrival_incidents_console_notify_update ON public.unrequested_arrival_incidents IS
    'Rule: an update of unrequested_arrival_incidents reaches the console''s live view. Mechanism: console: AFTER '
    'UPDATE OF amount, status, closed_at, decided_by, decision_reason row trigger, when ((OLD.amount, OLD.status, '
    'OLD.closed_at, OLD.decided_by, OLD.decision_reason) IS DISTINCT FROM (NEW.amount, NEW.status, NEW.closed_at, '
    'NEW.decided_by, NEW.decision_reason)), running notify_console_change. Without it: the console would show stale'
    ' payouts, balances and cases until reloaded.';
