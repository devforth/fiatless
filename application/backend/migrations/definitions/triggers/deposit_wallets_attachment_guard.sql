-- Rule: a deposit wallet is attached to a wallet of its own network, at that wallet's address.
-- Mechanism: re-check only: BEFORE INSERT or UPDATE OF wallet_id, blockchain_id, address row trigger running
--   validate_deposit_wallet_attachment.
-- Without it: a deposit could be credited to an address on another network.
CREATE TRIGGER deposit_wallets_attachment_guard BEFORE INSERT OR UPDATE OF wallet_id, blockchain_id, address ON public.deposit_wallets FOR EACH ROW EXECUTE FUNCTION public.validate_deposit_wallet_attachment();
COMMENT ON TRIGGER deposit_wallets_attachment_guard ON public.deposit_wallets IS
    'Rule: a deposit wallet is attached to a wallet of its own network, at that wallet''s address. Mechanism: '
    're-check only: BEFORE INSERT or UPDATE OF wallet_id, blockchain_id, address row trigger running '
    'validate_deposit_wallet_attachment. Without it: a deposit could be credited to an address on another network.';
