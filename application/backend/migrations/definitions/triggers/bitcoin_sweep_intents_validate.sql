-- Rule: a Bitcoin sweep intent signs over its run's active consolidation reservation on the same network and spends
--   all of it.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_new_bitcoin_sweep_intent.
-- Without it: a consolidation could leave reserved coins unspent and held forever, or spend coins it never
--   reserved.
CREATE TRIGGER bitcoin_sweep_intents_validate BEFORE INSERT ON public.bitcoin_sweep_intents FOR EACH ROW EXECUTE FUNCTION public.validate_new_bitcoin_sweep_intent();
COMMENT ON TRIGGER bitcoin_sweep_intents_validate ON public.bitcoin_sweep_intents IS
    'Rule: a Bitcoin sweep intent signs over its run''s active consolidation reservation on the same network and '
    'spends all of it. Mechanism: re-check only: BEFORE INSERT row trigger running '
    'validate_new_bitcoin_sweep_intent. Without it: a consolidation could leave reserved coins unspent and held '
    'forever, or spend coins it never reserved.';
