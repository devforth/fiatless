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

-- The confirmation worker's late claims read only the transactions a change may have given late work, not the
-- network's history: the writing transaction queues each one, and the idle tail drops it once nothing late is left.
CREATE TABLE public.late_work_transactions (
    chain_transaction_id uuid PRIMARY KEY,
    blockchain_id uuid NOT NULL,
    -- Treasury work only a point-in-time recovery holds: not read again until the recovery is accepted.
    held boolean NOT NULL DEFAULT false,
    queued_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT fk_late_work_transactions_transaction FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions (id, blockchain_id) ON DELETE CASCADE
);
CREATE INDEX idx_late_work_transactions_queue
    ON public.late_work_transactions (blockchain_id, queued_at, chain_transaction_id);

-- An address of ours whose ledger tracking of an asset changed: the treasury branch posts its debits only from the
-- block its tracking starts, so the idle tail queues the transactions with an unposted debit there.
CREATE TABLE public.late_work_addresses (
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    address text NOT NULL,
    -- New on every change, so the idle tail drops only a row it has read.
    generation uuid NOT NULL DEFAULT gen_random_uuid(),
    PRIMARY KEY (blockchain_id, chain_asset_id, address),
    CONSTRAINT fk_late_work_addresses_asset FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets (id, blockchain_id) ON DELETE CASCADE
);

-- Queues the transactions a statement wrote events, visibility or sweep links for. Sorted, so writers lock in one order.
CREATE FUNCTION public.queue_late_work_of_transactions()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    INSERT INTO public.late_work_transactions AS work (chain_transaction_id, blockchain_id)
    SELECT DISTINCT changed.chain_transaction_id, changed.blockchain_id
      FROM changed
     WHERE changed.chain_transaction_id IS NOT NULL
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO UPDATE SET held = false WHERE work.held;
    RETURN NULL;
END;
$function$;

-- Queues the transactions whose effects a statement named.
CREATE FUNCTION public.queue_late_work_of_effects()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    INSERT INTO public.late_work_transactions AS work (chain_transaction_id, blockchain_id)
    SELECT DISTINCT event.chain_transaction_id, event.blockchain_id
      FROM changed
      JOIN public.chain_events AS event ON event.id = changed.event_id AND event.blockchain_id = changed.blockchain_id
     WHERE event.chain_transaction_id IS NOT NULL
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO UPDATE SET held = false WHERE work.held;
    RETURN NULL;
END;
$function$;

-- A gate, a catch-up's or a Count's, lets the branch post what our addresses moved before it opened: every
-- confirmed transaction with an unposted, unnamed movement of the asset at an address of ours is queued.
CREATE FUNCTION public.queue_late_work_of_gate()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    INSERT INTO public.late_work_transactions AS work (chain_transaction_id, blockchain_id)
    SELECT DISTINCT event.chain_transaction_id, event.blockchain_id
      FROM public.treasury_funding_networks AS treasury
      JOIN public.wallets AS ours ON ours.meta_id = treasury.meta_id
     CROSS JOIN LATERAL (
         SELECT effect.id, effect.event_id
           FROM public.chain_effects AS effect
          WHERE effect.chain_asset_id = NEW.chain_asset_id AND effect.blockchain_id = NEW.blockchain_id
            AND effect.address = CASE WHEN treasury.namespace = 'eip155' THEN lower(ours.address)
                                      ELSE ours.address END
            AND effect.wallet_id IS NULL
         OFFSET 0) AS moved
      JOIN public.chain_events AS event ON event.id = moved.event_id AND event.blockchain_id = NEW.blockchain_id
      JOIN public.chain_transactions AS transaction
        ON transaction.id = event.chain_transaction_id AND transaction.blockchain_id = event.blockchain_id
       AND transaction.state = 'confirmed'
     WHERE treasury.blockchain_id = NEW.blockchain_id
       AND NOT EXISTS (SELECT 1 FROM public.project_asset_postings AS posting WHERE posting.chain_effect_id = moved.id)
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO UPDATE SET held = false WHERE work.held;
    RETURN NULL;
END;
$function$;

-- Queues the address and asset of every root a statement posted or re-applied, the treasury's own aside.
CREATE FUNCTION public.queue_late_work_of_postings()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    WITH RECURSIVE root AS (
        SELECT posting.chain_effect_id, posting.reverses_posting_id, 0 AS depth
          FROM inserted AS posting
         WHERE posting.chain_effect_id IS NOT NULL OR posting.reverses_posting_id IS NOT NULL
        UNION ALL
        SELECT parent.chain_effect_id, parent.reverses_posting_id, root.depth + 1
          FROM root
          JOIN public.project_asset_postings AS parent ON parent.id = root.reverses_posting_id
         WHERE root.chain_effect_id IS NULL AND root.depth < 64
    )
    INSERT INTO public.late_work_addresses AS tracked (blockchain_id, chain_asset_id, address)
    SELECT DISTINCT effect.blockchain_id, effect.chain_asset_id, effect.address
      FROM root
      JOIN public.chain_effects AS effect ON effect.id = root.chain_effect_id
     WHERE NOT EXISTS (
         SELECT 1 FROM public.treasury_funding_networks AS treasury
          WHERE treasury.blockchain_id = effect.blockchain_id AND treasury.address = effect.address)
     ORDER BY 1, 2, 3
    ON CONFLICT (blockchain_id, chain_asset_id, address) DO UPDATE SET generation = gen_random_uuid();
    RETURN NULL;
END;
$function$;

CREATE TRIGGER chain_events_queue_late_work_insert
    AFTER INSERT ON public.chain_events REFERENCING NEW TABLE AS changed
    FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();
CREATE TRIGGER chain_events_queue_late_work_update
    AFTER UPDATE ON public.chain_events REFERENCING NEW TABLE AS changed
    FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();
CREATE TRIGGER chain_effects_queue_late_work
    AFTER UPDATE ON public.chain_effects REFERENCING NEW TABLE AS changed
    FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_effects();
CREATE TRIGGER project_chain_transactions_queue_late_work
    AFTER INSERT ON public.project_chain_transactions REFERENCING NEW TABLE AS changed
    FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();
CREATE TRIGGER evm_sweep_transaction_links_queue_late_work
    AFTER INSERT ON public.evm_sweep_transaction_links REFERENCING NEW TABLE AS changed
    FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();
CREATE TRIGGER bitcoin_sweep_transaction_links_queue_late_work
    AFTER INSERT ON public.bitcoin_sweep_transaction_links REFERENCING NEW TABLE AS changed
    FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_transactions();
CREATE TRIGGER project_asset_postings_queue_late_work
    AFTER INSERT ON public.project_asset_postings REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_postings();
CREATE TRIGGER treasury_funding_gates_queue_late_work
    AFTER INSERT ON public.treasury_funding_gates
    FOR EACH ROW EXECUTE FUNCTION public.queue_late_work_of_gate();

-- Every transaction that may hold late work now, read once by the first idle cycles: each one still confirming, and
-- each confirmed one with an observed event or an unposted effect that names a wallet or sits at an address of ours.
INSERT INTO public.late_work_transactions (chain_transaction_id, blockchain_id)
SELECT transaction.id, transaction.blockchain_id
  FROM public.chain_transactions AS transaction
 WHERE transaction.state IN ('detected', 'confirming')
    OR (transaction.state = 'confirmed' AND (
        EXISTS (SELECT 1 FROM public.chain_events AS event
                 WHERE event.chain_transaction_id = transaction.id AND event.status = 'observed')
        OR EXISTS (
            SELECT 1
              FROM public.chain_events AS event
              JOIN public.chain_effects AS effect
                ON effect.event_id = event.id AND effect.blockchain_id = event.blockchain_id
             WHERE event.chain_transaction_id = transaction.id
               AND NOT EXISTS (
                   SELECT 1 FROM public.project_asset_postings AS posting WHERE posting.chain_effect_id = effect.id)
               AND (effect.wallet_id IS NOT NULL OR EXISTS (
                   SELECT 1
                     FROM public.wallets AS ours
                     JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id
                    WHERE meta.blockchain_id = effect.blockchain_id
                      AND (ours.address = effect.address OR lower(ours.address) = effect.address))))))
 ORDER BY transaction.created_at, transaction.id;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.late_work_transactions TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE, DELETE ON public.late_work_addresses TO fiatless_runtime;

COMMIT;
