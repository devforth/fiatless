-- Rule: a sweep leaves an active deposit wallet of its network for the bound treasury, or with a held payment it names
--   for the address and tag the shop's accepted answer names, at most the payment's amount, waiting only on a top-up of
--   its own address; a gas top-up sends the native asset to an active deposit wallet.
-- Mechanism: re-check only, before the insert.
-- Without it: a sweep could empty an address into anything but the treasury or what the shop answered.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_kind() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NEW.kind = 'sweep' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM public.deposit_wallets AS wallet
             WHERE wallet.id = NEW.source_wallet_id
               AND wallet.blockchain_id = NEW.blockchain_id
               AND wallet.status = 'active'
               AND wallet.address = NEW.source_address) THEN
            RAISE EXCEPTION 'a sweep leaves an active deposit wallet of its network, from that wallet''s address'
                USING ERRCODE = '23514', CONSTRAINT = 'sweep_leaves_an_active_deposit_wallet';
        END IF;
        IF NEW.payment_hold_id IS NULL AND NOT EXISTS (
            SELECT 1
              FROM public.chain_signer_bindings AS signer
             WHERE signer.blockchain_id = NEW.blockchain_id
               AND signer.main_address = NEW.destination_address) THEN
            RAISE EXCEPTION 'a sweep pays its network''s bound treasury'
                USING ERRCODE = '23514', CONSTRAINT = 'sweep_pays_the_treasury';
        END IF;
        IF NEW.payment_hold_id IS NOT NULL AND NOT EXISTS (
            SELECT 1
              FROM public.payment_holds AS hold
             WHERE hold.id = NEW.payment_hold_id
               AND hold.status = 'sending'
               AND hold.blockchain_id = NEW.blockchain_id
               AND hold.deposit_wallet_id = NEW.source_wallet_id
               AND hold.chain_asset_id = NEW.chain_asset_id
               AND hold.destination_address = NEW.destination_address
               AND hold.destination_tag IS NOT DISTINCT FROM NEW.destination_tag
               AND hold.amount >= NEW.amount) THEN
            RAISE EXCEPTION 'a held payment leaves only to the address and tag its accepted answer names, at most its amount'
                USING ERRCODE = '23514', CONSTRAINT = 'return_follows_its_answer';
        END IF;
        IF NEW.after_withdrawal_id IS NOT NULL AND NOT EXISTS (
            SELECT 1
              FROM public.withdrawals AS top_up
             WHERE top_up.id = NEW.after_withdrawal_id
               AND top_up.blockchain_id = NEW.blockchain_id
               AND top_up.kind = 'gas_top_up'
               AND top_up.destination_address = NEW.source_address) THEN
            RAISE EXCEPTION 'a sweep waits only on a gas top-up of its own address'
                USING ERRCODE = '23514', CONSTRAINT = 'sweep_waits_on_its_own_gas_top_up';
        END IF;
    ELSIF NEW.kind = 'gas_top_up' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM public.chain_assets AS asset
             WHERE asset.id = NEW.chain_asset_id
               AND asset.blockchain_id = NEW.blockchain_id
               AND asset.standard = 'native') THEN
            RAISE EXCEPTION 'a gas top-up sends its network''s native asset'
                USING ERRCODE = '23514', CONSTRAINT = 'gas_top_up_is_native';
        END IF;
        IF NOT EXISTS (
            SELECT 1
              FROM public.deposit_wallets AS wallet
             WHERE wallet.blockchain_id = NEW.blockchain_id
               AND wallet.status = 'active'
               AND wallet.address = NEW.destination_address) THEN
            RAISE EXCEPTION 'a gas top-up reaches an active deposit wallet of its network'
                USING ERRCODE = '23514', CONSTRAINT = 'gas_top_up_reaches_a_deposit_wallet';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE TRIGGER withdrawals_kind_guard BEFORE INSERT ON public.withdrawals FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_kind();
