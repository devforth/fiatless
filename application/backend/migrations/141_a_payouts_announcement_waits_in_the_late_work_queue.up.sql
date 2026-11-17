BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- A payout's announcement is late work: the late claims read it from the queue, never the network's payouts. A payout's
-- status move can end the hold on its transaction's announcement, so it queues the transactions its bytes landed in, in
-- any state: one still confirming stays queued until it confirms.
CREATE FUNCTION public.queue_late_work_of_payout()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    INSERT INTO public.late_work_transactions AS work (chain_transaction_id, blockchain_id)
    SELECT landed.id, landed.blockchain_id
      FROM public.signed_transaction_intents AS intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
     WHERE intent.withdrawal_id = NEW.id
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO UPDATE SET held = false WHERE work.held;
    RETURN NULL;
END;
$function$;

CREATE TRIGGER withdrawals_queue_late_work
    AFTER UPDATE OF status ON public.withdrawals
    FOR EACH ROW WHEN (OLD.status IS DISTINCT FROM NEW.status)
    EXECUTE FUNCTION public.queue_late_work_of_payout();

-- A role can make a transaction announced where its visibility row was already there.
CREATE TRIGGER project_chain_transaction_roles_queue_late_work
    AFTER INSERT ON public.project_chain_transaction_roles REFERENCING NEW TABLE AS changed
    FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();

-- What the late payout claim could still announce, read once here: each confirmed transaction of a payout's own bytes
-- not yet announced in its generation, and no longer held (a held one is queued as its payout's status moves). An EVM
-- payout's is always announced (its runtime's AnnounceEveryPayout); another family's when it is the install's own
-- payment, was announced before, or paid a customer address.
INSERT INTO public.late_work_transactions (chain_transaction_id, blockchain_id)
SELECT DISTINCT landed.id, landed.blockchain_id
  FROM public.signed_transaction_intents AS intent
  JOIN public.chain_transactions AS landed
    ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
  JOIN public.project_chain_transaction_roles AS role ON role.chain_transaction_id = landed.id
 WHERE landed.state = 'confirmed'
   AND (intent.protocol = 'evm' OR role.role <> 'withdrawal' OR EXISTS (
        SELECT 1 FROM public.outbox_events AS told
         WHERE told.aggregate_type = 'chain_transaction' AND told.aggregate_id = landed.id::text) OR EXISTS (
        SELECT 1 FROM public.withdrawals AS paid
          JOIN public.deposit_wallets AS customer
            ON customer.blockchain_id = paid.blockchain_id AND customer.address = paid.destination_address
         WHERE paid.id = intent.withdrawal_id))
   AND NOT EXISTS (
       SELECT 1 FROM public.outbox_events AS announced
        WHERE announced.deduplication_key = 'chain-transaction:' || landed.id::text || ':confirmed:' ||
              landed.inclusion_block_hash || ':canonicality-generation:' || landed.canonicality_generation::text)
   AND NOT EXISTS (
       SELECT 1 FROM public.signed_transaction_intents AS holding
         JOIN public.withdrawals AS payout
           ON payout.id = holding.withdrawal_id AND payout.blockchain_id = holding.blockchain_id
        WHERE holding.blockchain_id = landed.blockchain_id AND holding.tx_hash = landed.tx_hash
          AND (payout.status IN ('queued', 'signing', 'broadcast') OR (payout.status = 'confirming' AND
               public.withdrawal_transfer_movement(payout.id, landed.id) IN ('short', 'unclear'))))
 ORDER BY 1
ON CONFLICT (chain_transaction_id) DO NOTHING;

COMMIT;
