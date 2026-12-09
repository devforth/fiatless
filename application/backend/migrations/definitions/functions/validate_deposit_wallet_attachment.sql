-- Rule: a deposit wallet is attached to a wallet of its own network, at that wallet's address.
-- Mechanism: re-check only, before the insert or update.
-- Without it: a deposit could be credited to an address on another network.
CREATE OR REPLACE FUNCTION public.validate_deposit_wallet_attachment() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    attached_address TEXT;
BEGIN
    IF NEW.wallet_id IS NULL THEN
        RETURN NEW;
    END IF;

    SELECT wallet.address
      INTO attached_address
      FROM public.wallets wallet
      JOIN public.wallet_meta metadata ON metadata.id = wallet.meta_id
     WHERE wallet.id = NEW.wallet_id
       AND metadata.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'deposit wallet attachment does not belong to requested blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF attached_address IS DISTINCT FROM NEW.address THEN
        RAISE EXCEPTION 'deposit wallet address differs from attached wallet address'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_deposit_wallet_attachment() IS
    'Rule: a deposit wallet is attached to a wallet of its own network, at that wallet''s address. Mechanism: '
    're-check only, before the insert or update. Without it: a deposit could be credited to an address on another '
    'network.';

REVOKE ALL ON FUNCTION public.validate_deposit_wallet_attachment() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_deposit_wallet_attachment() TO fiatless_runtime;

-- Rule: a deposit wallet is attached to a wallet of its own network, at that wallet's address.
-- Mechanism: re-check only: BEFORE INSERT or UPDATE OF wallet_id, blockchain_id, address row trigger running
--   validate_deposit_wallet_attachment.
-- Without it: a deposit could be credited to an address on another network.
CREATE OR REPLACE TRIGGER deposit_wallets_attachment_guard BEFORE INSERT OR UPDATE OF wallet_id, blockchain_id, address ON public.deposit_wallets FOR EACH ROW EXECUTE FUNCTION public.validate_deposit_wallet_attachment();
COMMENT ON TRIGGER deposit_wallets_attachment_guard ON public.deposit_wallets IS
    'Rule: a deposit wallet is attached to a wallet of its own network, at that wallet''s address. Mechanism: '
    're-check only: BEFORE INSERT or UPDATE OF wallet_id, blockchain_id, address row trigger running '
    'validate_deposit_wallet_attachment. Without it: a deposit could be credited to an address on another network.';
