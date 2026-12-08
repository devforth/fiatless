-- Rule: a new effect at an active deposit address is linked to its wallet and its transaction gets the deposit
--   role, when the deposit accepts the effect's asset, as the writer would link it.
-- Mechanism: advisory lock: AFTER INSERT statement trigger running name_requested_effect_at_insert.
-- Without it: a deposit the writer missed would never be credited, or one to an asset it refused would be.
CREATE TRIGGER chain_effects_name_requested_wallet AFTER INSERT ON public.chain_effects REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.name_requested_effect_at_insert();
COMMENT ON TRIGGER chain_effects_name_requested_wallet ON public.chain_effects IS
    'Rule: a new effect at an active deposit address is linked to its wallet and its transaction gets the deposit '
    'role, when the deposit accepts the effect''s asset, as the writer would link it. Mechanism: advisory lock: '
    'AFTER INSERT statement trigger running name_requested_effect_at_insert. Without it: a deposit the writer '
    'missed would never be credited, or one to an asset it refused would be.';
