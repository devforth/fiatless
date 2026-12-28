-- Rule: a payment's hold opens waiting, with no answer, keeps its payment, wallet, coin and network, and once released
--   or returned never changes. It is sent to an address only as an answer of now within the payout limits, or as the
--   person whose sending it the console recorded since its last answer names; from then on the answer stays, and the
--   amount never grows, until the send ended.
-- Mechanism: re-check only, on insert and update; an answer to send without a person takes the payout approval lock.
-- Without it: an answer nobody gave could free held money or send it to any address past every limit, or a released
--   payment could be held or sent again.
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
    IF NOT (CASE OLD.status
            WHEN 'waiting' THEN NEW.status IN ('waiting', 'needs_approval', 'sending', 'released')
            WHEN 'needs_approval' THEN NEW.status IN ('needs_approval', 'sending', 'released')
            WHEN 'sending' THEN NEW.status IN ('sending', 'returned', 'waiting')
            ELSE FALSE END) THEN
        RAISE EXCEPTION 'payment hold % cannot go from % to %', OLD.id, OLD.status, NEW.status
            USING ERRCODE = '55000', CONSTRAINT = 'payment_hold_status_moves';
    END IF;
    IF OLD.status <> 'waiting' AND NEW.amount > OLD.amount OR
       OLD.status = 'sending' AND NEW.status <> 'waiting' AND
       (NEW.destination_address, NEW.destination_tag, NEW.approved_by, NEW.usd_value, NEW.new_destination, NEW.answered_at)
       IS DISTINCT FROM
       (OLD.destination_address, OLD.destination_tag, OLD.approved_by, OLD.usd_value, OLD.new_destination, OLD.answered_at)
    THEN
        RAISE EXCEPTION 'payment hold % is answered: its address, its time and its approval stay, and its amount only falls', OLD.id
            USING ERRCODE = '55000', CONSTRAINT = 'payment_hold_keeps_its_answer';
    END IF;
    IF NEW.status = 'sending' AND OLD.status <> 'sending' THEN
        NEW.new_destination := NOT public.payout_destination_known(NEW.blockchain_id, NEW.destination_address,
                                                                   NEW.destination_tag);
        IF NEW.approved_by IS NULL THEN
            PERFORM public.validate_payout_limits(NEW.destination_address, NEW.usd_value, NEW.new_destination,
                                                  NEW.answered_at);
        ELSIF NOT EXISTS (
                SELECT 1
                  FROM public.audit_events AS decision
                 WHERE decision.target_type = 'payment_hold' AND decision.target_id = NEW.id::text
                   AND decision.action = 'admin_console.held_payments.send' AND decision.actor_type = 'admin_user'
                   AND decision.actor_id = NEW.approved_by
                   -- One approval lets one answer through: the next begins after this one's time.
                   AND decision.occurred_at >= COALESCE(OLD.answered_at, OLD.created_at)
                   AND decision.occurred_at <= NEW.answered_at) OR
              -- A person lets through what the shop asked for, not another address.
              OLD.status = 'needs_approval' AND
              (NEW.destination_address, NEW.destination_tag) IS DISTINCT FROM (OLD.destination_address, OLD.destination_tag)
        THEN
            RAISE EXCEPTION 'only a person''s approval in the console sends payment hold % past the payout limits', OLD.id
                USING ERRCODE = '23514', CONSTRAINT = 'payment_hold_approved_in_the_console';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE TRIGGER payment_holds_guard BEFORE INSERT OR UPDATE ON public.payment_holds FOR EACH ROW EXECUTE FUNCTION public.protect_payment_hold();
