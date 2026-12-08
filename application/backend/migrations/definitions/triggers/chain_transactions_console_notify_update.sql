-- Rule: an update of chain_transactions reaches the console's live view.
-- Mechanism: console: AFTER UPDATE OF state, current_confirmation_count, remaining_confirmation_count,
--   progress_percent, scanner_stale, sender_address, recipient_address, fee, confirmed_at row trigger, when
--   ((((old.state)::text IS DISTINCT FROM (new.state)::text) OR (old.current_confirmation_count IS DISTINCT FROM
--   new.current_confirmation_count) OR (old.remaining_confirmation_count IS DISTINCT FROM
--   new.remaining_confirmation_count) OR (old.progress_percent IS DISTINCT FROM new.progress_percent) OR
--   (old.scanner_stale IS DISTINCT FROM new.scanner_stale) OR (old.sender_address IS DISTINCT FROM
--   new.sender_address) OR (old.recipient_address IS DISTINCT FROM new.recipient_address) OR (old.fee IS DISTINCT
--   FROM new.fee) OR (old.confirmed_at IS DISTINCT FROM new.confirmed_at))), running notify_console_change.
-- Without it: the console would show stale payouts, balances and cases until reloaded.
CREATE TRIGGER chain_transactions_console_notify_update AFTER UPDATE OF state, current_confirmation_count, remaining_confirmation_count, progress_percent, scanner_stale, sender_address, recipient_address, fee, confirmed_at ON public.chain_transactions FOR EACH ROW WHEN ((((old.state)::text IS DISTINCT FROM (new.state)::text) OR (old.current_confirmation_count IS DISTINCT FROM new.current_confirmation_count) OR (old.remaining_confirmation_count IS DISTINCT FROM new.remaining_confirmation_count) OR (old.progress_percent IS DISTINCT FROM new.progress_percent) OR (old.scanner_stale IS DISTINCT FROM new.scanner_stale) OR (old.sender_address IS DISTINCT FROM new.sender_address) OR (old.recipient_address IS DISTINCT FROM new.recipient_address) OR (old.fee IS DISTINCT FROM new.fee) OR (old.confirmed_at IS DISTINCT FROM new.confirmed_at))) EXECUTE FUNCTION public.notify_console_change();
COMMENT ON TRIGGER chain_transactions_console_notify_update ON public.chain_transactions IS
    'Rule: an update of chain_transactions reaches the console''s live view. Mechanism: console: AFTER UPDATE OF '
    'state, current_confirmation_count, remaining_confirmation_count, progress_percent, scanner_stale, '
    'sender_address, recipient_address, fee, confirmed_at row trigger, when ((((old.state)::text IS DISTINCT FROM '
    '(new.state)::text) OR (old.current_confirmation_count IS DISTINCT FROM new.current_confirmation_count) OR '
    '(old.remaining_confirmation_count IS DISTINCT FROM new.remaining_confirmation_count) OR (old.progress_percent '
    'IS DISTINCT FROM new.progress_percent) OR (old.scanner_stale IS DISTINCT FROM new.scanner_stale) OR '
    '(old.sender_address IS DISTINCT FROM new.sender_address) OR (old.recipient_address IS DISTINCT FROM '
    'new.recipient_address) OR (old.fee IS DISTINCT FROM new.fee) OR (old.confirmed_at IS DISTINCT FROM '
    'new.confirmed_at))), running notify_console_change. Without it: the console would show stale payouts, balances'
    ' and cases until reloaded.';
