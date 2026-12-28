-- Rule: a payment's hold opens waiting, with no answer, keeps its payment, wallet, coin and network, and once released
--   never changes.
-- Mechanism: re-check only, on insert and update.
-- Without it: an answer nobody gave could free held money, or a released payment could be held or sent again.
CREATE OR REPLACE FUNCTION public.protect_payment_hold() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'waiting' OR NEW.answered_at IS NOT NULL THEN
            RAISE EXCEPTION 'a payment''s hold opens waiting, with no answer'
                USING ERRCODE = '23514', CONSTRAINT = 'payment_hold_opens_waiting';
        END IF;
        RETURN NEW;
    END IF;
    IF (NEW.id, NEW.blockchain_id, NEW.chain_transaction_id, NEW.deposit_wallet_id, NEW.chain_asset_id, NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.blockchain_id, OLD.chain_transaction_id, OLD.deposit_wallet_id, OLD.chain_asset_id, OLD.created_at)
    THEN
        RAISE EXCEPTION 'a payment''s hold keeps its payment, wallet, coin and network'
            USING ERRCODE = '55000', CONSTRAINT = 'payment_hold_keeps_its_payment';
    END IF;
    IF OLD.status <> 'waiting' OR NEW.status NOT IN ('waiting', 'released') THEN
        RAISE EXCEPTION 'payment hold % cannot go from % to %', OLD.id, OLD.status, NEW.status
            USING ERRCODE = '55000', CONSTRAINT = 'payment_hold_status_moves';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE TRIGGER payment_holds_guard BEFORE INSERT OR UPDATE ON public.payment_holds FOR EACH ROW EXECUTE FUNCTION public.protect_payment_hold();
