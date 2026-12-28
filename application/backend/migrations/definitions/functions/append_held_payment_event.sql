-- Rule: every change of a held payment's status is announced once, in the transaction that wrote it.
-- Mechanism: kept total: inserts the outbox event as the row changes, under a key of its own, as a hold can wait twice.
-- Without it: a shop would learn only by asking that its payment was sent, came back to it or waits for a person.
CREATE OR REPLACE FUNCTION public.append_held_payment_event() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    INSERT INTO public.outbox_events (
        id, deduplication_key, event_type, aggregate_type,
        aggregate_id, payload, occurred_at, created_at
    )
    SELECT gen_random_uuid(),
           'held-payment:' || NEW.id::text || ':' || gen_random_uuid()::text,
           'held_payment.updated',
           'chain_transaction',
           NEW.chain_transaction_id::text,
           public.held_payment(NEW.id) - 'id' || jsonb_build_object(
               'held_payment_id', NEW.id,
               'transaction_id', NEW.chain_transaction_id,
               'network_id', NEW.blockchain_id,
               'network', chain.code,
               'wallet_id', deposit.id,
               'external_id', deposit.external_id),
           clock_timestamp(),
           clock_timestamp()
      FROM public.blockchains AS blockchain
      JOIN public.chains AS chain ON chain.id = blockchain.chain_id
      JOIN public.deposit_wallets AS deposit ON deposit.id = NEW.deposit_wallet_id
     WHERE blockchain.id = NEW.blockchain_id;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE TRIGGER payment_holds_append_event AFTER UPDATE ON public.payment_holds FOR EACH ROW WHEN ((old.status IS DISTINCT FROM new.status)) EXECUTE FUNCTION public.append_held_payment_event();
