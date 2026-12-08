-- Rule: a wallet whose address or root changes recounts its movements.
-- Mechanism: kept total: AFTER UPDATE OF id, address, meta_id row trigger, when ((OLD.id, OLD.address, OLD.meta_id)
--   IS DISTINCT FROM (NEW.id, NEW.address, NEW.meta_id)), running recount_movements_of_changed_wallet.
-- Without it: a wallet would keep the movements of its old address.
CREATE TRIGGER wallets_recount_moved_wallet_movements
    AFTER UPDATE OF id, address, meta_id ON public.wallets
    FOR EACH ROW WHEN ((OLD.id, OLD.address, OLD.meta_id) IS DISTINCT FROM (NEW.id, NEW.address, NEW.meta_id))
    EXECUTE FUNCTION public.recount_movements_of_changed_wallet();
COMMENT ON TRIGGER wallets_recount_moved_wallet_movements ON public.wallets IS
    'Rule: a wallet whose address or root changes recounts its movements. Mechanism: kept total: AFTER UPDATE OF '
    'id, address, meta_id row trigger, when ((OLD.id, OLD.address, OLD.meta_id) IS DISTINCT FROM (NEW.id, '
    'NEW.address, NEW.meta_id)), running recount_movements_of_changed_wallet. Without it: a wallet would keep the '
    'movements of its old address.';
