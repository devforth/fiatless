-- Rule: a transaction's kept own-spend verdicts go when one of its effects is written, moved or deleted.
-- Mechanism: kept total, per statement on chain_effects' inserts and deletes and per row on a move. It runs with JIT
--   and sequential scans off (definitions/README.md, Planner settings).
-- Without it: a pending payment could be listed by a verdict its effects no longer give.
CREATE OR REPLACE FUNCTION public.forget_pending_own_spends_of_changed_effects() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    touched uuid[];
BEGIN
    IF TG_LEVEL = 'ROW' THEN
        SELECT array_agg(DISTINCT event.chain_transaction_id) INTO touched
          FROM public.chain_events AS event
         WHERE event.id IN (OLD.event_id, NEW.event_id) AND event.chain_transaction_id IS NOT NULL;
    ELSIF TG_OP = 'INSERT' THEN
        SELECT array_agg(DISTINCT event.chain_transaction_id) INTO touched
          FROM (SELECT DISTINCT effect.event_id FROM inserted AS effect) AS effect
         CROSS JOIN LATERAL (
               SELECT event.chain_transaction_id FROM public.chain_events AS event WHERE event.id = effect.event_id
               OFFSET 0) AS event
         WHERE event.chain_transaction_id IS NOT NULL;
    ELSE
        SELECT array_agg(DISTINCT event.chain_transaction_id) INTO touched
          FROM (SELECT DISTINCT effect.event_id FROM deleted AS effect) AS effect
         CROSS JOIN LATERAL (
               SELECT event.chain_transaction_id FROM public.chain_events AS event WHERE event.id = effect.event_id
               OFFSET 0) AS event
         WHERE event.chain_transaction_id IS NOT NULL;
    END IF;
    IF touched IS NOT NULL THEN
        PERFORM public.forget_pending_own_spends(touched);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.forget_pending_own_spends_of_changed_effects() IS
    'Rule: a transaction''s kept own-spend verdicts go when one of its effects is written, moved or deleted. '
    'Mechanism: kept total, per statement on chain_effects'' inserts and deletes and per row on a move. It runs with '
    'JIT and sequential scans off (definitions/README.md, Planner settings). Without it: a pending payment could be '
    'listed by a verdict its effects no longer give.';

REVOKE ALL ON FUNCTION public.forget_pending_own_spends_of_changed_effects() FROM PUBLIC;

-- Rule: a transaction's kept own-spend verdicts go when one of its effects is written, moved or deleted.
-- Mechanism: kept total: AFTER INSERT statement trigger running forget_pending_own_spends_of_changed_effects.
-- Without it: a pending payment could be listed by a verdict its effects no longer give.
CREATE OR REPLACE TRIGGER chain_effects_forget_pending_own_spends AFTER INSERT ON public.chain_effects REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.forget_pending_own_spends_of_changed_effects();
COMMENT ON TRIGGER chain_effects_forget_pending_own_spends ON public.chain_effects IS
    'Rule: a transaction''s kept own-spend verdicts go when one of its effects is written, moved or deleted. '
    'Mechanism: kept total: AFTER INSERT statement trigger running forget_pending_own_spends_of_changed_effects. '
    'Without it: a pending payment could be listed by a verdict its effects no longer give.';

-- Rule: a transaction's kept own-spend verdicts go when one of its effects is written, moved or deleted.
-- Mechanism: kept total: AFTER DELETE statement trigger running forget_pending_own_spends_of_changed_effects.
-- Without it: a pending payment could be listed by a verdict its effects no longer give.
CREATE OR REPLACE TRIGGER chain_effects_forget_deleted_pending_own_spends AFTER DELETE ON public.chain_effects REFERENCING OLD TABLE AS deleted FOR EACH STATEMENT EXECUTE FUNCTION public.forget_pending_own_spends_of_changed_effects();
COMMENT ON TRIGGER chain_effects_forget_deleted_pending_own_spends ON public.chain_effects IS
    'Rule: a transaction''s kept own-spend verdicts go when one of its effects is written, moved or deleted. '
    'Mechanism: kept total: AFTER DELETE statement trigger running forget_pending_own_spends_of_changed_effects. '
    'Without it: a pending payment could be listed by a verdict its effects no longer give.';

-- Rule: a transaction's kept own-spend verdicts go when one of its effects is written, moved or deleted.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount row trigger, when
--   the effect moved, running forget_pending_own_spends_of_changed_effects; naming its wallet does not fire it.
-- Without it: a pending payment could be listed by a verdict its effects no longer give.
CREATE OR REPLACE TRIGGER chain_effects_forget_moved_pending_own_spends AFTER UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount ON public.chain_effects FOR EACH ROW WHEN (((old.blockchain_id, old.event_id, old.chain_asset_id, old.address, old.amount) IS DISTINCT FROM (new.blockchain_id, new.event_id, new.chain_asset_id, new.address, new.amount))) EXECUTE FUNCTION public.forget_pending_own_spends_of_changed_effects();
COMMENT ON TRIGGER chain_effects_forget_moved_pending_own_spends ON public.chain_effects IS
    'Rule: a transaction''s kept own-spend verdicts go when one of its effects is written, moved or deleted. '
    'Mechanism: kept total: AFTER UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount row trigger, '
    'when the effect moved, running forget_pending_own_spends_of_changed_effects; naming its wallet does not fire '
    'it. Without it: a pending payment could be listed by a verdict its effects no longer give.';
