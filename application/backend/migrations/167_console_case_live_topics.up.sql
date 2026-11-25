BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- The Cases badge counts undecided arrivals and open deposit gaps: their tables tell the console when a count or a
-- listed amount moves. In the order the workers write; a follow or a reading that moves only its time or block is silent.
CREATE TRIGGER unrequested_arrival_incidents_console_notify
    AFTER INSERT ON public.unrequested_arrival_incidents
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER unrequested_arrival_incidents_console_notify_update
    AFTER UPDATE OF amount, status, closed_at, decided_by, decision_reason
    ON public.unrequested_arrival_incidents
    FOR EACH ROW
    WHEN ((OLD.amount, OLD.status, OLD.closed_at, OLD.decided_by, OLD.decision_reason)
          IS DISTINCT FROM
          (NEW.amount, NEW.status, NEW.closed_at, NEW.decided_by, NEW.decision_reason))
    EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER unrequested_arrival_payments_console_notify
    AFTER INSERT OR DELETE ON public.unrequested_arrival_payments
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER unrequested_arrival_payments_console_notify_update
    AFTER UPDATE OF amount ON public.unrequested_arrival_payments
    FOR EACH ROW
    WHEN (OLD.amount IS DISTINCT FROM NEW.amount)
    EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER deposit_gap_incidents_console_notify
    AFTER INSERT ON public.deposit_gap_incidents
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER deposit_gap_incidents_console_notify_update
    AFTER UPDATE OF status, chain_balance, ledger_balance, delta, closed_at, credited_by, credit_reason, credit_tx_hash
    ON public.deposit_gap_incidents
    FOR EACH ROW
    WHEN ((OLD.status, OLD.chain_balance, OLD.ledger_balance, OLD.delta, OLD.closed_at, OLD.credited_by,
           OLD.credit_reason, OLD.credit_tx_hash)
          IS DISTINCT FROM
          (NEW.status, NEW.chain_balance, NEW.ledger_balance, NEW.delta, NEW.closed_at, NEW.credited_by,
           NEW.credit_reason, NEW.credit_tx_hash))
    EXECUTE FUNCTION public.notify_console_change();

-- Home's Latest reads each treasury's newest movements: by the wallet and its time, not every movement it ever had.
CREATE INDEX idx_wallet_movements_wallet_time ON public.wallet_movements (wallet_id, event_time);

COMMIT;
