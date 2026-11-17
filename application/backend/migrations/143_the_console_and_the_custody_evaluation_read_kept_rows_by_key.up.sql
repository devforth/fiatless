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

-- Writers wait until the rows below are taken from the history: a write between a read and its trigger would be kept
-- by neither. The sweep lane's tables first, sessions at their head, as its writers take them.
LOCK TABLE public.evm_sweep_sessions, public.evm_sweep_signed_transaction_intents, public.evm_sweep_transaction_links,
           public.bitcoin_sweep_intents, public.bitcoin_sweep_transaction_links,
           public.chain_transactions, public.chain_events, public.chain_effects, public.project_asset_postings,
           public.signed_transaction_intents, public.wallet_meta, public.chain_runtime_identities, public.wallets
    IN SHARE ROW EXCLUSIVE MODE;

-- Every function below runs with JIT off, and those that read by key with sequential scans off: a session keeps a
-- statement's first plan, made while a table was small (migration 138).

-- How effects spell an address: EVM effects store it lowercase, every other family as written (the console views'
-- rule). Inlined where it is called.
CREATE FUNCTION public.effect_address_spelling(namespace text, address text)
RETURNS text
LANGUAGE sql
IMMUTABLE
AS $function$
    SELECT CASE WHEN namespace = 'eip155' THEN lower(address) ELSE address END
$function$;

-- Each wallet of ours per asset and transaction, as wallet_transactions summed it from the history: its balance deltas
-- and fees in events not orphaned, and the latest block and time among all its events. Kept by the statements that
-- write effects, events and wallets, so the console reads a movement, a transaction's or a wallet's by key.
CREATE TABLE public.wallet_movements (
    wallet_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    amount numeric NOT NULL,
    event_time timestamptz,
    block_position bigint,
    PRIMARY KEY (wallet_id, chain_asset_id, chain_transaction_id)
);
-- The console's row id.
CREATE UNIQUE INDEX uq_wallet_movements_console_id ON public.wallet_movements
    ((wallet_id::text || ':' || chain_asset_id::text || ':' || chain_transaction_id::text));
-- A transaction's movements in the console's order: by the transaction alone, stale statistics walked the network's
-- newest movements for a page of an airdrop's.
CREATE INDEX idx_wallet_movements_transaction ON public.wallet_movements (chain_transaction_id, event_time);
CREATE INDEX idx_wallet_movements_network_time ON public.wallet_movements (blockchain_id, event_time);

-- Each inserted effect's wallet of ours by its address alone, then its event by key (OFFSET 0): one effect's rows
-- added. Joined to the wallets' meta, the lookup read every wallet of the network once per effect on no statistics.
CREATE FUNCTION public.count_inserted_wallet_movements()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    INSERT INTO public.wallet_movements AS kept (
        wallet_id, chain_asset_id, chain_transaction_id, blockchain_id, amount, event_time, block_position)
    SELECT ours.id, effect.chain_asset_id, event.chain_transaction_id, effect.blockchain_id,
           COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0),
           max(event.event_time), max(event.block_position)
      FROM inserted AS effect
     CROSS JOIN LATERAL (
           SELECT ours.id
             FROM (SELECT ours.id, ours.address, ours.meta_id FROM public.wallets AS ours
                    WHERE ours.address = effect.address OR lower(ours.address) = effect.address
                   OFFSET 0) AS ours
             JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id
             JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
            WHERE meta.blockchain_id = effect.blockchain_id
              AND public.effect_address_spelling(runtime.namespace, ours.address) = effect.address
           OFFSET 0) AS ours
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.chain_transaction_id, event.status, event.event_time, event.block_position
             FROM public.chain_events AS event WHERE event.id = effect.event_id
           OFFSET 0) AS event
     WHERE effect.kind IN ('balance_delta', 'fee') AND event.blockchain_id = effect.blockchain_id
       AND event.chain_transaction_id IS NOT NULL
     GROUP BY 1, 2, 3, 4
     ORDER BY 1, 2, 3
    ON CONFLICT (wallet_id, chain_asset_id, chain_transaction_id) DO UPDATE
       SET amount = kept.amount + EXCLUDED.amount,
           event_time = GREATEST(kept.event_time, EXCLUDED.event_time),
           block_position = GREATEST(kept.block_position, EXCLUDED.block_position);
    RETURN NULL;
END;
$function$;

-- The movements of these transactions summed again from their events and effects: a sum loses a value only this way.
-- Their kept rows are locked first, so a writer adding to one commits before the sums read it.
CREATE FUNCTION public.recount_wallet_movements(transaction_ids uuid[])
RETURNS void
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    PERFORM 1 FROM public.wallet_movements AS kept
      WHERE kept.chain_transaction_id = ANY (transaction_ids)
      ORDER BY kept.wallet_id, kept.chain_asset_id, kept.chain_transaction_id
        FOR UPDATE;
    WITH fresh AS (
        SELECT ours.id AS wallet_id, effect.chain_asset_id, event.chain_transaction_id, event.blockchain_id,
               COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) AS amount,
               max(event.event_time) AS event_time, max(event.block_position) AS block_position
          FROM (SELECT DISTINCT touched.id FROM unnest(transaction_ids) AS touched (id)) AS touched
         CROSS JOIN LATERAL (
               SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status, event.event_time,
                      event.block_position
                 FROM public.chain_events AS event WHERE event.chain_transaction_id = touched.id
               OFFSET 0) AS event
         CROSS JOIN LATERAL (
               SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, effect.amount, effect.kind
                 FROM public.chain_effects AS effect WHERE effect.event_id = event.id
               OFFSET 0) AS effect
         CROSS JOIN LATERAL (
               SELECT ours.id
                 FROM (SELECT ours.id, ours.address, ours.meta_id FROM public.wallets AS ours
                        WHERE ours.address = effect.address OR lower(ours.address) = effect.address
                       OFFSET 0) AS ours
                 JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id
                 JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
                WHERE meta.blockchain_id = effect.blockchain_id
                  AND public.effect_address_spelling(runtime.namespace, ours.address) = effect.address
               OFFSET 0) AS ours
         WHERE effect.blockchain_id = event.blockchain_id AND effect.kind IN ('balance_delta', 'fee')
         GROUP BY 1, 2, 3, 4
    ), gone AS (
        DELETE FROM public.wallet_movements AS kept
         WHERE kept.chain_transaction_id = ANY (transaction_ids)
           AND NOT EXISTS (
               SELECT 1 FROM fresh
                WHERE fresh.wallet_id = kept.wallet_id AND fresh.chain_asset_id = kept.chain_asset_id
                  AND fresh.chain_transaction_id = kept.chain_transaction_id)
    )
    INSERT INTO public.wallet_movements AS kept (
        wallet_id, chain_asset_id, chain_transaction_id, blockchain_id, amount, event_time, block_position)
    SELECT fresh.wallet_id, fresh.chain_asset_id, fresh.chain_transaction_id, fresh.blockchain_id, fresh.amount,
           fresh.event_time, fresh.block_position
      FROM fresh
     ORDER BY 1, 2, 3
    ON CONFLICT (wallet_id, chain_asset_id, chain_transaction_id) DO UPDATE
       SET blockchain_id = EXCLUDED.blockchain_id, amount = EXCLUDED.amount, event_time = EXCLUDED.event_time,
           block_position = EXCLUDED.block_position
     -- As text: a sum of the same value at another scale reads differently on the console.
     WHERE (kept.blockchain_id, kept.amount::text, kept.event_time, kept.block_position)
           IS DISTINCT FROM (EXCLUDED.blockchain_id, EXCLUDED.amount::text, EXCLUDED.event_time, EXCLUDED.block_position);
END;
$function$;

-- These wallets' movements summed again from their histories: each asset of the network's effects at the address by
-- index, then each one's event by key.
CREATE FUNCTION public.recount_wallet_movements_of_wallets(wallet_ids uuid[])
RETURNS void
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    DELETE FROM public.wallet_movements AS kept WHERE kept.wallet_id = ANY (wallet_ids);
    INSERT INTO public.wallet_movements (
        wallet_id, chain_asset_id, chain_transaction_id, blockchain_id, amount, event_time, block_position)
    SELECT ours.id, effect.chain_asset_id, event.chain_transaction_id, effect.blockchain_id,
           COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0),
           max(event.event_time), max(event.block_position)
      FROM public.wallets AS ours
      JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id
      JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
      JOIN public.chain_assets AS asset ON asset.blockchain_id = meta.blockchain_id
     CROSS JOIN LATERAL (
           SELECT effect.event_id, effect.blockchain_id, effect.chain_asset_id, effect.amount, effect.kind
             FROM public.chain_effects AS effect
            WHERE effect.chain_asset_id = asset.id
              AND effect.address = public.effect_address_spelling(runtime.namespace, ours.address)
           OFFSET 0) AS effect
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.chain_transaction_id, event.status, event.event_time, event.block_position
             FROM public.chain_events AS event WHERE event.id = effect.event_id
           OFFSET 0) AS event
     WHERE ours.id = ANY (wallet_ids) AND effect.kind IN ('balance_delta', 'fee')
       AND effect.blockchain_id = meta.blockchain_id AND event.blockchain_id = effect.blockchain_id
       AND event.chain_transaction_id IS NOT NULL
     GROUP BY 1, 2, 3, 4
     ORDER BY 1, 2, 3;
END;
$function$;

-- No writer deletes an effect; one that did takes it out of its transaction's movements.
CREATE FUNCTION public.recount_wallet_movements_of_deleted_effects()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    PERFORM public.recount_wallet_movements(ARRAY(
        SELECT DISTINCT event.chain_transaction_id
          FROM deleted AS effect
         CROSS JOIN LATERAL (
               SELECT event.chain_transaction_id FROM public.chain_events AS event WHERE event.id = effect.event_id
               OFFSET 0) AS event
         WHERE event.chain_transaction_id IS NOT NULL));
    RETURN NULL;
END;
$function$;

-- No writer moves an effect; one that did moves it between its old and new transactions' movements.
CREATE FUNCTION public.recount_wallet_movements_of_moved_effect()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    PERFORM public.recount_wallet_movements(ARRAY(
        SELECT event.chain_transaction_id FROM public.chain_events AS event
         WHERE event.id IN (OLD.event_id, NEW.event_id) AND event.chain_transaction_id IS NOT NULL));
    RETURN NULL;
END;
$function$;

-- An event orphaned or restored, moved to another block or time, or to another transaction, sums its transactions
-- again; a confirmation changes none of what a movement sums, so it finds nothing. Changed events are found by grouping
-- their old and new rows, never by joining them (migration 138).
CREATE FUNCTION public.recount_wallet_movements_of_changed_events()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
DECLARE
    touched uuid[];
BEGIN
    SELECT array_agg(DISTINCT changed.chain_transaction_id) INTO touched
      FROM (SELECT version.chain_transaction_id
              FROM (SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status = 'orphaned' AS orphaned,
                           event.event_time, event.block_position, 1 AS sign
                      FROM new_events AS event
                    UNION ALL
                    SELECT event.id, event.blockchain_id, event.chain_transaction_id, event.status = 'orphaned',
                           event.event_time, event.block_position, -1
                      FROM old_events AS event) AS version
             GROUP BY version.id, version.blockchain_id, version.chain_transaction_id, version.orphaned,
                      version.event_time, version.block_position
            HAVING sum(version.sign) <> 0) AS changed
     WHERE changed.chain_transaction_id IS NOT NULL;
    IF touched IS NOT NULL THEN
        PERFORM public.recount_wallet_movements(touched);
    END IF;
    RETURN NULL;
END;
$function$;

-- Wallets added in one statement: their movements summed from their histories at once (per row, 10,000 wallets
-- written in one statement took 15 s, each recount planned again).
CREATE FUNCTION public.count_movements_of_inserted_wallets()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    PERFORM public.recount_wallet_movements_of_wallets(ARRAY(SELECT inserted.id FROM inserted));
    RETURN NULL;
END;
$function$;

CREATE FUNCTION public.forget_movements_of_deleted_wallets()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    DELETE FROM public.wallet_movements AS kept WHERE kept.wallet_id = ANY (ARRAY(SELECT deleted.id FROM deleted));
    RETURN NULL;
END;
$function$;

-- A wallet moved to another address, network or id: its movements are summed again from its history.
CREATE FUNCTION public.recount_movements_of_changed_wallet()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    DELETE FROM public.wallet_movements AS kept WHERE kept.wallet_id = OLD.id;
    PERFORM public.recount_wallet_movements_of_wallets(ARRAY[NEW.id]);
    RETURN NULL;
END;
$function$;

-- A network's runtime or wallet meta changed: how its effects spell our addresses may have changed with it.
CREATE FUNCTION public.recount_movements_of_changed_network()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    PERFORM public.recount_wallet_movements_of_wallets(ARRAY(
        SELECT ours.id
          FROM public.wallet_meta AS meta
          JOIN public.wallets AS ours ON ours.meta_id = meta.id
         WHERE meta.blockchain_id IN (
               SELECT changed.blockchain_id
                 FROM (SELECT CASE WHEN TG_OP <> 'INSERT' THEN OLD.blockchain_id END AS blockchain_id
                       UNION
                       SELECT CASE WHEN TG_OP <> 'DELETE' THEN NEW.blockchain_id END) AS changed)));
    RETURN NULL;
END;
$function$;

-- Only the triggers write a kept row: any other write would part it from the history it keeps.
CREATE FUNCTION public.reject_direct_kept_row_write()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
AS $function$
BEGIN
    IF pg_trigger_depth() < 2 THEN
        RAISE EXCEPTION '% is written only by the statements whose history it keeps', TG_TABLE_NAME
            USING ERRCODE = '55000';
    END IF;
    RETURN CASE TG_OP WHEN 'DELETE' THEN OLD ELSE NEW END;
END;
$function$;

SELECT public.recount_wallet_movements_of_wallets(ARRAY(SELECT ours.id FROM public.wallets AS ours));

CREATE TRIGGER chain_effects_count_wallet_movements
    AFTER INSERT ON public.chain_effects REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.count_inserted_wallet_movements();
CREATE TRIGGER chain_effects_recount_deleted_wallet_movements
    AFTER DELETE ON public.chain_effects REFERENCING OLD TABLE AS deleted
    FOR EACH STATEMENT EXECUTE FUNCTION public.recount_wallet_movements_of_deleted_effects();
CREATE TRIGGER chain_effects_recount_moved_wallet_movement
    AFTER UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount, kind ON public.chain_effects
    FOR EACH ROW
    WHEN ((OLD.blockchain_id, OLD.event_id, OLD.chain_asset_id, OLD.address, OLD.amount, OLD.kind)
          IS DISTINCT FROM (NEW.blockchain_id, NEW.event_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind))
    EXECUTE FUNCTION public.recount_wallet_movements_of_moved_effect();
CREATE TRIGGER chain_events_recount_wallet_movements
    AFTER UPDATE ON public.chain_events REFERENCING OLD TABLE AS old_events NEW TABLE AS new_events
    FOR EACH STATEMENT EXECUTE FUNCTION public.recount_wallet_movements_of_changed_events();
CREATE TRIGGER wallets_count_wallet_movements
    AFTER INSERT ON public.wallets REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.count_movements_of_inserted_wallets();
CREATE TRIGGER wallets_forget_wallet_movements
    AFTER DELETE ON public.wallets REFERENCING OLD TABLE AS deleted
    FOR EACH STATEMENT EXECUTE FUNCTION public.forget_movements_of_deleted_wallets();
CREATE TRIGGER wallets_recount_moved_wallet_movements
    AFTER UPDATE OF id, address, meta_id ON public.wallets
    FOR EACH ROW WHEN ((OLD.id, OLD.address, OLD.meta_id) IS DISTINCT FROM (NEW.id, NEW.address, NEW.meta_id))
    EXECUTE FUNCTION public.recount_movements_of_changed_wallet();
CREATE TRIGGER wallet_meta_recount_wallet_movements
    AFTER UPDATE OF blockchain_id ON public.wallet_meta
    FOR EACH ROW WHEN (OLD.blockchain_id IS DISTINCT FROM NEW.blockchain_id)
    EXECUTE FUNCTION public.recount_movements_of_changed_network();
CREATE TRIGGER chain_runtime_identities_recount_wallet_movements
    AFTER INSERT OR DELETE ON public.chain_runtime_identities
    FOR EACH ROW EXECUTE FUNCTION public.recount_movements_of_changed_network();
CREATE TRIGGER chain_runtime_identities_recount_moved_wallet_movements
    AFTER UPDATE OF blockchain_id, namespace ON public.chain_runtime_identities
    FOR EACH ROW
    WHEN (OLD.blockchain_id IS DISTINCT FROM NEW.blockchain_id OR OLD.namespace IS DISTINCT FROM NEW.namespace)
    EXECUTE FUNCTION public.recount_movements_of_changed_network();
CREATE TRIGGER wallet_movements_follow_effects
    BEFORE INSERT OR UPDATE OR DELETE ON public.wallet_movements
    FOR EACH ROW EXECUTE FUNCTION public.reject_direct_kept_row_write();

GRANT SELECT, INSERT, UPDATE, DELETE ON public.wallet_movements TO fiatless_runtime;
GRANT EXECUTE ON FUNCTION public.effect_address_spelling(text, text), public.recount_wallet_movements(uuid[]),
    public.recount_wallet_movements_of_wallets(uuid[]) TO fiatless_runtime;

-- What can still leave a custody reading unsettled, instead of the network's payout and consolidation history: a
-- payout's signed transaction that landed while the payout has no settlement posting, and a consolidation's that landed
-- with no link. Kept by the statements that write transactions, intents, postings and links; postings, intents and
-- links are append-only, so a settled or linked landing never waits again.
CREATE TABLE public.unsettled_payout_landings (
    signed_transaction_intent_id uuid PRIMARY KEY,
    withdrawal_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    chain_transaction_id uuid NOT NULL
);
CREATE INDEX idx_unsettled_payout_landings_network ON public.unsettled_payout_landings (blockchain_id);
CREATE INDEX idx_unsettled_payout_landings_withdrawal ON public.unsettled_payout_landings (withdrawal_id);
CREATE INDEX idx_unsettled_payout_landings_transaction ON public.unsettled_payout_landings (chain_transaction_id);

CREATE TABLE public.unlinked_sweep_landings (
    chain_transaction_id uuid PRIMARY KEY,
    blockchain_id uuid NOT NULL
);
CREATE INDEX idx_unlinked_sweep_landings_network ON public.unlinked_sweep_landings (blockchain_id);

-- These landed transactions' places on both lists set again, each by key alone (OFFSET 0).
CREATE FUNCTION public.refresh_landings(transaction_ids uuid[])
RETURNS void
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    DELETE FROM public.unsettled_payout_landings AS waiting WHERE waiting.chain_transaction_id = ANY (transaction_ids);
    INSERT INTO public.unsettled_payout_landings (signed_transaction_intent_id, withdrawal_id, blockchain_id,
                                                  chain_transaction_id)
    SELECT intent.id, intent.withdrawal_id, landed.blockchain_id, landed.id
      FROM (SELECT DISTINCT touched.id FROM unnest(transaction_ids) AS touched (id)) AS touched
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id, landed.tx_hash
             FROM public.chain_transactions AS landed WHERE landed.id = touched.id
           OFFSET 0) AS landed
     -- By hash alone (migration 142's index), then the network: on statistics of a young table a probe by both keys
     -- was priced through the (network, signed bytes) index and read the network's every intent.
     CROSS JOIN LATERAL (
           SELECT intent.id, intent.withdrawal_id, intent.blockchain_id
             FROM public.signed_transaction_intents AS intent
            WHERE intent.tx_hash = landed.tx_hash
           OFFSET 0) AS intent
     WHERE intent.blockchain_id = landed.blockchain_id AND NOT EXISTS (
           SELECT 1 FROM public.project_asset_postings AS settled
            WHERE settled.withdrawal_id = intent.withdrawal_id AND settled.source_type = 'withdrawal_settlement')
     ORDER BY 1
    ON CONFLICT (signed_transaction_intent_id) DO NOTHING;
    DELETE FROM public.unlinked_sweep_landings AS waiting WHERE waiting.chain_transaction_id = ANY (transaction_ids);
    INSERT INTO public.unlinked_sweep_landings (chain_transaction_id, blockchain_id)
    SELECT landed.id, landed.blockchain_id
      FROM (SELECT DISTINCT touched.id FROM unnest(transaction_ids) AS touched (id)) AS touched
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id, landed.tx_hash
             FROM public.chain_transactions AS landed WHERE landed.id = touched.id
           OFFSET 0) AS landed
     WHERE EXISTS (SELECT 1
                     FROM (SELECT intent.blockchain_id FROM public.evm_sweep_signed_transaction_intents AS intent
                            WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id)
           AND NOT EXISTS (SELECT 1 FROM public.evm_sweep_transaction_links AS link
                            WHERE link.chain_transaction_id = landed.id)
        OR EXISTS (SELECT 1 FROM public.bitcoin_sweep_intents AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id AND intent.txid = landed.tx_hash)
           AND NOT EXISTS (SELECT 1 FROM public.bitcoin_sweep_transaction_links AS link
                            WHERE link.chain_transaction_id = landed.id)
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO NOTHING;
END;
$function$;

-- A landed transaction a payout or a consolidation signed: three probes by key, and nothing more for any other.
CREATE FUNCTION public.queue_landings_of_inserted_transactions()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
DECLARE
    ours uuid[];
BEGIN
    SELECT array_agg(landed.id ORDER BY landed.id) INTO ours
      FROM inserted AS landed
     WHERE EXISTS (SELECT 1
                     FROM (SELECT intent.blockchain_id FROM public.signed_transaction_intents AS intent
                            WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id)
        OR EXISTS (SELECT 1
                     FROM (SELECT intent.blockchain_id FROM public.evm_sweep_signed_transaction_intents AS intent
                            WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id)
        OR EXISTS (SELECT 1 FROM public.bitcoin_sweep_intents AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id AND intent.txid = landed.tx_hash);
    IF ours IS NOT NULL THEN
        PERFORM public.refresh_landings(ours);
    END IF;
    RETURN NULL;
END;
$function$;

-- A transaction whose hash or network a writer changed, or one deleted, takes its places on the lists with it.
CREATE FUNCTION public.requeue_landings_of_changed_transaction()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    PERFORM public.refresh_landings(ARRAY[NEW.id]);
    RETURN NULL;
END;
$function$;

CREATE FUNCTION public.forget_landings_of_deleted_transactions()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    DELETE FROM public.unsettled_payout_landings AS waiting
     WHERE waiting.chain_transaction_id = ANY (ARRAY(SELECT deleted.id FROM deleted));
    DELETE FROM public.unlinked_sweep_landings AS waiting
     WHERE waiting.chain_transaction_id = ANY (ARRAY(SELECT deleted.id FROM deleted));
    RETURN NULL;
END;
$function$;

-- An intent signed after its transaction landed (a recovery's), found by its hash alone, its network checked after:
-- ANDed with the network, statistics from when the table was tiny took an index that leads with the network and read
-- every transaction of it once per intent.
CREATE FUNCTION public.queue_landings_of_payout_intents()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
DECLARE
    landings uuid[];
BEGIN
    SELECT array_agg(landed.id ORDER BY landed.id) INTO landings
      FROM inserted AS intent
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id FROM public.chain_transactions AS landed
            WHERE landed.tx_hash = intent.tx_hash
           OFFSET 0) AS landed
     WHERE landed.blockchain_id = intent.blockchain_id;
    IF landings IS NOT NULL THEN
        PERFORM public.refresh_landings(landings);
    END IF;
    RETURN NULL;
END;
$function$;

CREATE FUNCTION public.queue_landings_of_sweep_intents()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
DECLARE
    landings uuid[];
BEGIN
    SELECT array_agg(landed.id ORDER BY landed.id) INTO landings
      FROM inserted AS intent
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id FROM public.chain_transactions AS landed
            WHERE landed.tx_hash = intent.tx_hash
           OFFSET 0) AS landed
     WHERE landed.blockchain_id = intent.blockchain_id;
    IF landings IS NOT NULL THEN
        PERFORM public.refresh_landings(landings);
    END IF;
    RETURN NULL;
END;
$function$;

CREATE FUNCTION public.queue_landings_of_bitcoin_sweep_intents()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
DECLARE
    landings uuid[];
BEGIN
    SELECT array_agg(DISTINCT landed.id) INTO landings
      FROM inserted AS intent
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id FROM public.chain_transactions AS landed
            WHERE landed.tx_hash = intent.txid
           OFFSET 0) AS landed
     WHERE landed.blockchain_id = intent.blockchain_id;
    IF landings IS NOT NULL THEN
        PERFORM public.refresh_landings(landings);
    END IF;
    RETURN NULL;
END;
$function$;

-- A payout's settlement posting settles every landing of it, each found by its payout: as a join to the postings, one
-- statement of 100,000 settlements beside as many landings waiting ran past 20 minutes.
CREATE FUNCTION public.settle_landings_of_postings()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    DELETE FROM public.unsettled_payout_landings AS waiting
     WHERE waiting.withdrawal_id = ANY (ARRAY(
           SELECT posting.withdrawal_id FROM inserted AS posting
            WHERE posting.source_type = 'withdrawal_settlement' AND posting.withdrawal_id IS NOT NULL));
    RETURN NULL;
END;
$function$;

-- A consolidation's link takes its landing off the list.
CREATE FUNCTION public.settle_landings_of_links()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
DECLARE
    linked uuid[];
BEGIN
    SELECT array_agg(DISTINCT link.chain_transaction_id) INTO linked FROM inserted AS link;
    IF linked IS NOT NULL THEN
        PERFORM public.refresh_landings(linked);
    END IF;
    RETURN NULL;
END;
$function$;

-- Every landing waiting now, as the custody evaluation read them from the history before this migration.
INSERT INTO public.unsettled_payout_landings (signed_transaction_intent_id, withdrawal_id, blockchain_id,
                                              chain_transaction_id)
SELECT intent.id, intent.withdrawal_id, landed.blockchain_id, landed.id
  FROM public.signed_transaction_intents AS intent
  JOIN public.chain_transactions AS landed
    ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
 WHERE NOT EXISTS (
       SELECT 1 FROM public.project_asset_postings AS settled
        WHERE settled.withdrawal_id = intent.withdrawal_id AND settled.source_type = 'withdrawal_settlement');
SELECT public.refresh_landings(ARRAY(
    SELECT landed.id
      FROM public.evm_sweep_signed_transaction_intents AS intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash
    UNION
    SELECT landed.id
      FROM public.bitcoin_sweep_intents AS intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.txid));

CREATE TRIGGER chain_transactions_queue_landings
    AFTER INSERT ON public.chain_transactions REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.queue_landings_of_inserted_transactions();
CREATE TRIGGER chain_transactions_requeue_landings
    AFTER UPDATE OF blockchain_id, tx_hash ON public.chain_transactions
    FOR EACH ROW WHEN ((OLD.blockchain_id, OLD.tx_hash) IS DISTINCT FROM (NEW.blockchain_id, NEW.tx_hash))
    EXECUTE FUNCTION public.requeue_landings_of_changed_transaction();
CREATE TRIGGER chain_transactions_forget_landings
    AFTER DELETE ON public.chain_transactions REFERENCING OLD TABLE AS deleted
    FOR EACH STATEMENT EXECUTE FUNCTION public.forget_landings_of_deleted_transactions();
CREATE TRIGGER signed_transaction_intents_queue_landings
    AFTER INSERT ON public.signed_transaction_intents REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.queue_landings_of_payout_intents();
CREATE TRIGGER evm_sweep_signed_transaction_intents_queue_landings
    AFTER INSERT ON public.evm_sweep_signed_transaction_intents REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.queue_landings_of_sweep_intents();
CREATE TRIGGER bitcoin_sweep_intents_queue_landings
    AFTER INSERT ON public.bitcoin_sweep_intents REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.queue_landings_of_bitcoin_sweep_intents();
CREATE TRIGGER project_asset_postings_settle_landings
    AFTER INSERT ON public.project_asset_postings REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.settle_landings_of_postings();
CREATE TRIGGER evm_sweep_transaction_links_settle_landings
    AFTER INSERT ON public.evm_sweep_transaction_links REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.settle_landings_of_links();
CREATE TRIGGER bitcoin_sweep_transaction_links_settle_landings
    AFTER INSERT ON public.bitcoin_sweep_transaction_links REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.settle_landings_of_links();
CREATE TRIGGER unsettled_payout_landings_follow_landings
    BEFORE INSERT OR UPDATE OR DELETE ON public.unsettled_payout_landings
    FOR EACH ROW EXECUTE FUNCTION public.reject_direct_kept_row_write();
CREATE TRIGGER unlinked_sweep_landings_follow_landings
    BEFORE INSERT OR UPDATE OR DELETE ON public.unlinked_sweep_landings
    FOR EACH ROW EXECUTE FUNCTION public.reject_direct_kept_row_write();

GRANT SELECT, INSERT, UPDATE, DELETE ON public.unsettled_payout_landings, public.unlinked_sweep_landings
    TO fiatless_runtime;
GRANT EXECUTE ON FUNCTION public.refresh_landings(uuid[]) TO fiatless_runtime;

-- Version 125's rows; each movement by key from wallet_movements, its transaction by key, never a wallet's history.
CREATE OR REPLACE VIEW public.wallet_transactions AS
SELECT
    movement.wallet_id::text || ':' || movement.chain_asset_id::text || ':' || movement.chain_transaction_id::text AS id,
    movement.wallet_id,
    movement.chain_asset_id,
    movement.chain_transaction_id,
    movement.blockchain_id,
    chain_tx.tx_hash,
    chain_tx.state,
    chain_tx.current_confirmation_count,
    chain_tx.required_confirmation_count,
    chain_tx.remaining_confirmation_count,
    chain_tx.progress_percent,
    chain_tx.confirmation_mode,
    chain_tx.current_phase,
    chain_tx.target_phase,
    chain_tx.scanner_stale,
    chain_tx.sender_address,
    chain_tx.recipient_address,
    chain_tx.fee,
    chain_tx.confirmed_at,
    COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol,
    movement.amount            AS wallet_amount,
    movement.event_time,
    movement.block_position
  FROM public.wallet_movements AS movement
 CROSS JOIN LATERAL (
       SELECT chain_tx.tx_hash, chain_tx.state, chain_tx.current_confirmation_count,
              chain_tx.required_confirmation_count, chain_tx.remaining_confirmation_count, chain_tx.progress_percent,
              chain_tx.confirmation_mode, chain_tx.current_phase, chain_tx.target_phase, chain_tx.scanner_stale,
              chain_tx.sender_address, chain_tx.recipient_address, chain_tx.fee, chain_tx.confirmed_at
         FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = movement.chain_transaction_id
       OFFSET 0) AS chain_tx
  JOIN public.chain_assets AS asset ON asset.id = movement.chain_asset_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id;

-- Version 125's rows. Settled: each customer's kept movements of its requested assets by key (wallet_movements), the
-- payment by key, and its verdict (sqlfrag.OwnSpend) last, in a lateral of its own: inline, its estimate outweighed every
-- join, and on stale statistics each movement scanned every customer. Pending: as version 125 reads them.
CREATE OR REPLACE VIEW public.customer_payments AS
SELECT movement.wallet_id::text || ':' || movement.chain_asset_id::text || ':' || movement.chain_transaction_id::text AS id,
       deposit.id          AS deposit_wallet_id,
       deposit.external_id AS customer,
       deposit.address     AS deposit_address,
       deposit.blockchain_id, movement.chain_asset_id, movement.chain_transaction_id, payment.tx_hash,
       COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol,
       movement.amount,
       payment.state, payment.current_confirmation_count, payment.required_confirmation_count,
       payment.remaining_confirmation_count, payment.progress_percent, payment.confirmation_mode,
       payment.current_phase, payment.target_phase, payment.scanner_stale,
       payment.sender_address, movement.event_time, movement.block_position,
       payment.confirmed_at
  FROM public.wallet_movements AS movement
  -- The network is the deposit's (its wallet's): the movements' network index ANDed into each customer's movements
  -- read all of the network's once per customer on absent statistics.
  JOIN public.deposit_wallets AS deposit ON deposit.wallet_id = movement.wallet_id
  JOIN public.deposit_wallet_requested_assets AS requested
    ON requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = movement.chain_asset_id
   AND requested.blockchain_id = deposit.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = movement.chain_asset_id
 CROSS JOIN LATERAL (
       SELECT payment.id, payment.blockchain_id, payment.tx_hash, payment.state, payment.current_confirmation_count,
              payment.required_confirmation_count, payment.remaining_confirmation_count, payment.progress_percent,
              payment.confirmation_mode, payment.current_phase, payment.target_phase, payment.scanner_stale,
              payment.sender_address, payment.confirmed_at
         FROM public.chain_transactions AS payment WHERE payment.id = movement.chain_transaction_id
       OFFSET 0) AS payment
 CROSS JOIN LATERAL (
       SELECT COALESCE((
		SELECT verdict.sent_by_own_wallet FROM own_spend_verdicts AS verdict
		 WHERE verdict.chain_transaction_id = payment.id AND verdict.chain_asset_id = asset.id
		   AND payment.state = 'confirmed'),
		((EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = payment.sender_address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(payment.sender_address))))
		OR (payment.sender_address IS NULL AND EXISTS (
			SELECT 1 FROM chain_events AS spent_event
			 CROSS JOIN LATERAL (
			       SELECT spent.address, spent.amount, spent.blockchain_id FROM chain_effects AS spent
			        WHERE spent.event_id = spent_event.id
			       OFFSET 0) AS spent
			 WHERE spent_event.chain_transaction_id = payment.id
			   AND spent.blockchain_id = spent_event.blockchain_id AND spent.amount < 0
			   AND (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spent.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spent.address))))))
		OR EXISTS (
			SELECT 1 FROM (
			       SELECT spent.address FROM chain_events AS spent_event
			        CROSS JOIN LATERAL (
			              SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
			                FROM chain_effects AS spent
			               WHERE spent.event_id = spent_event.id
			              OFFSET 0) AS spent
			        WHERE spent_event.chain_transaction_id = payment.id
			          AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = asset.id
			          AND spent_event.status <> 'orphaned'
			        GROUP BY spent.address
			       HAVING sum(spent.amount) < 0) AS spender
			 WHERE (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spender.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spender.address))))))) AS own
       OFFSET 0) AS judged
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE movement.amount > 0 AND payment.state NOT IN ('detected', 'confirming') AND NOT judged.own
UNION ALL
SELECT deposit.wallet_id::text || ':' || asset.id::text || ':' || payment.id::text,
       deposit.id, deposit.external_id, deposit.address,
       payment.blockchain_id, asset.id, payment.id, payment.tx_hash,
       COALESCE(coin.symbol, token.symbol, asset.asset_key), paid.amount,
       payment.state, payment.current_confirmation_count, payment.required_confirmation_count,
       payment.remaining_confirmation_count, payment.progress_percent, payment.confirmation_mode,
       payment.current_phase, payment.target_phase, payment.scanner_stale,
       payment.sender_address, paid.event_time, paid.block_position, payment.confirmed_at
  FROM public.chain_transactions AS payment
 CROSS JOIN LATERAL (
       SELECT moved.chain_asset_id, ((EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = payment.sender_address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(payment.sender_address))))
		OR (payment.sender_address IS NULL AND EXISTS (
			SELECT 1 FROM chain_events AS spent_event
			 CROSS JOIN LATERAL (
			       SELECT spent.address, spent.amount, spent.blockchain_id FROM chain_effects AS spent
			        WHERE spent.event_id = spent_event.id
			       OFFSET 0) AS spent
			 WHERE spent_event.chain_transaction_id = payment.id
			   AND spent.blockchain_id = spent_event.blockchain_id AND spent.amount < 0
			   AND (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spent.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spent.address))))))
		OR EXISTS (
			SELECT 1 FROM (
			       SELECT spent.address FROM chain_events AS spent_event
			        CROSS JOIN LATERAL (
			              SELECT spent.address, spent.amount, spent.blockchain_id, spent.chain_asset_id
			                FROM chain_effects AS spent
			               WHERE spent.event_id = spent_event.id
			              OFFSET 0) AS spent
			        WHERE spent_event.chain_transaction_id = payment.id
			          AND spent.blockchain_id = spent_event.blockchain_id AND spent.chain_asset_id = moved.chain_asset_id
			          AND spent_event.status <> 'orphaned'
			        GROUP BY spent.address
			       HAVING sum(spent.amount) < 0) AS spender
			 WHERE (EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND own.address = spender.address)
		OR (EXISTS (
			SELECT 1 FROM chain_runtime_identities AS runtime
			 WHERE runtime.blockchain_id = payment.blockchain_id AND runtime.namespace = 'eip155')
		AND EXISTS (
			SELECT 1 FROM wallets AS own JOIN wallet_meta AS meta ON meta.id = own.meta_id
			 WHERE meta.blockchain_id = payment.blockchain_id
			   AND lower(own.address) = lower(spender.address)))))) AS own
         FROM (SELECT DISTINCT effect.chain_asset_id
                 FROM public.chain_events AS event
                CROSS JOIN LATERAL (
                      SELECT effect.chain_asset_id FROM public.chain_effects AS effect WHERE effect.event_id = event.id
                      OFFSET 0) AS effect
                WHERE event.chain_transaction_id = payment.id) AS moved
       OFFSET 0) AS judged
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = payment.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = judged.chain_asset_id
 CROSS JOIN LATERAL (
       SELECT deposit.id AS deposit_wallet_id,
              COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) AS amount,
              max(event.event_time) AS event_time, max(event.block_position) AS block_position
         FROM (SELECT event.id, event.status, event.event_time, event.block_position, event.blockchain_id
                 FROM public.chain_events AS event WHERE event.chain_transaction_id = payment.id
               OFFSET 0) AS event
        CROSS JOIN LATERAL (
              SELECT effect.amount, effect.address, effect.chain_asset_id, effect.kind, effect.blockchain_id
                FROM public.chain_effects AS effect WHERE effect.event_id = event.id
              OFFSET 0) AS effect
        CROSS JOIN LATERAL (
              SELECT deposit.id, deposit.wallet_id, deposit.address, deposit.blockchain_id
                FROM public.deposit_wallets AS deposit WHERE lower(deposit.address) = lower(effect.address)
              OFFSET 0) AS deposit
        CROSS JOIN LATERAL (
              SELECT requested.blockchain_id FROM public.deposit_wallet_requested_assets AS requested
               WHERE requested.deposit_wallet_id = deposit.id AND requested.chain_asset_id = judged.chain_asset_id
              OFFSET 0) AS requested
        WHERE NOT judged.own AND event.blockchain_id = payment.blockchain_id
          AND effect.chain_asset_id = judged.chain_asset_id AND effect.kind IN ('balance_delta', 'fee')
          AND effect.blockchain_id = payment.blockchain_id
          AND deposit.blockchain_id = payment.blockchain_id AND deposit.wallet_id IS NOT NULL
          AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(deposit.address) ELSE deposit.address END
          AND requested.blockchain_id = deposit.blockchain_id
        GROUP BY deposit.id
       HAVING COALESCE(sum(effect.amount) FILTER (WHERE event.status <> 'orphaned'), 0) > 0) AS paid
  JOIN public.deposit_wallets AS deposit ON deposit.id = paid.deposit_wallet_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE payment.state IN ('detected', 'confirming');

COMMIT;
