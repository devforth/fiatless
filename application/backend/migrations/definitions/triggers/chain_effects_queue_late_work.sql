-- Rule: an effect that changes queues its transaction for the confirmation worker's late pass.
-- Mechanism: kept total: AFTER UPDATE statement trigger running queue_late_work_of_effects.
-- Without it: a corrected effect would never be posted or reversed.
CREATE TRIGGER chain_effects_queue_late_work AFTER UPDATE ON public.chain_effects REFERENCING NEW TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_effects();
COMMENT ON TRIGGER chain_effects_queue_late_work ON public.chain_effects IS
    'Rule: an effect that changes queues its transaction for the confirmation worker''s late pass. Mechanism: kept '
    'total: AFTER UPDATE statement trigger running queue_late_work_of_effects. Without it: a corrected effect would'
    ' never be posted or reversed.';
