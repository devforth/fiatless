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

-- Writers wait until the sums below are taken: a write between a sum and its trigger would be counted by neither.
-- Transactions, events, effects, then postings, the order the scanner and the confirmation worker write them.
LOCK TABLE public.chain_transactions, public.chain_events, public.chain_effects, public.project_asset_postings,
           public.deposit_gap_incidents, public.wallet_meta, public.chain_runtime_identities, public.deposit_wallets,
           public.chain_sweep_policies, public.evm_sweep_items, public.evm_sweep_leg_executions
    IN SHARE ROW EXCLUSIVE MODE;

-- Every function below runs with JIT off: a block's thousands of rows would compile its plan on each statement. Those
-- that read by key run with sequential scans off: a session keeps a statement's first plan, and one made while a table
-- was small scanned it whole once per row as it grew (7 s to 65 s an airdrop of 10,000). That plan also keeps the
-- transition table's first size, so an update's changed rows are found by grouping its old and new rows: a join of the
-- two, planned for one row, compares every pair (32 s at 20,000).

-- Each address's custody per asset, as custody readings and the treasury page count it: its balance deltas and fees
-- in canonical blocks the policy confirmed. Kept by the statements that write effects and events, so a reader takes it
-- by key and reads only the blocks above its own position.
CREATE TABLE public.chain_address_balances (
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    address text NOT NULL,
    confirmed numeric NOT NULL,
    PRIMARY KEY (blockchain_id, chain_asset_id, address)
);

-- Each effect's event by its key alone (OFFSET 0): ANDed with the network, stale statistics pick an index that
-- leads with the network and read every event of it once per effect.
CREATE FUNCTION public.count_inserted_chain_address_balances()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    INSERT INTO public.chain_address_balances AS balance (blockchain_id, chain_asset_id, address, confirmed)
    SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, sum(effect.amount)
      FROM inserted AS effect
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.status, event.finality, event.block_position
             FROM public.chain_events AS event WHERE event.id = effect.event_id
           OFFSET 0) AS event
     WHERE effect.kind IN ('balance_delta', 'fee') AND event.blockchain_id = effect.blockchain_id
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND event.block_position IS NOT NULL
     GROUP BY 1, 2, 3
     ORDER BY 1, 2, 3
    ON CONFLICT (blockchain_id, chain_asset_id, address) DO UPDATE SET confirmed = balance.confirmed + EXCLUDED.confirmed;
    RETURN NULL;
END;
$function$;

CREATE FUNCTION public.count_deleted_chain_address_balances()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    INSERT INTO public.chain_address_balances AS balance (blockchain_id, chain_asset_id, address, confirmed)
    SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, -sum(effect.amount)
      FROM deleted AS effect
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.status, event.finality, event.block_position
             FROM public.chain_events AS event WHERE event.id = effect.event_id
           OFFSET 0) AS event
     WHERE effect.kind IN ('balance_delta', 'fee') AND event.blockchain_id = effect.blockchain_id
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND event.block_position IS NOT NULL
     GROUP BY 1, 2, 3
     ORDER BY 1, 2, 3
    ON CONFLICT (blockchain_id, chain_asset_id, address) DO UPDATE SET confirmed = balance.confirmed + EXCLUDED.confirmed;
    RETURN NULL;
END;
$function$;

-- No writer moves an effect; one that did moves its count with it, and a posted one its treasury's count too.
CREATE FUNCTION public.count_moved_chain_address_balance()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    IF EXISTS (SELECT 1 FROM public.project_asset_postings AS posting WHERE posting.chain_effect_id = NEW.id) THEN
        PERFORM public.recount_treasury_posted_balances(network)
           FROM (SELECT DISTINCT unnest(ARRAY[OLD.blockchain_id, NEW.blockchain_id]) AS network) AS moved;
    END IF;
    INSERT INTO public.chain_address_balances AS balance (blockchain_id, chain_asset_id, address, confirmed)
    SELECT moved.blockchain_id, moved.chain_asset_id, moved.address, sum(moved.amount)
      FROM (SELECT OLD.blockchain_id, OLD.chain_asset_id, OLD.address, -OLD.amount AS amount, OLD.kind, OLD.event_id
            UNION ALL
            SELECT NEW.blockchain_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind, NEW.event_id) AS moved
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.status, event.finality, event.block_position
             FROM public.chain_events AS event WHERE event.id = moved.event_id
           OFFSET 0) AS event
     WHERE moved.kind IN ('balance_delta', 'fee') AND event.blockchain_id = moved.blockchain_id
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND event.block_position IS NOT NULL
     GROUP BY 1, 2, 3
     ORDER BY 1, 2, 3
    ON CONFLICT (blockchain_id, chain_asset_id, address) DO UPDATE SET confirmed = balance.confirmed + EXCLUDED.confirmed;
    RETURN NULL;
END;
$function$;

-- An event that starts or stops counting moves its effects in or out: a confirmation, a reorg, a re-anchor.
CREATE FUNCTION public.count_changed_chain_address_balances()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    INSERT INTO public.chain_address_balances AS balance (blockchain_id, chain_asset_id, address, confirmed)
    SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, sum(changed.sign * effect.amount)
      FROM (SELECT counted.id, counted.blockchain_id, sum(counted.sign) AS sign
              FROM (SELECT event.id, event.blockchain_id, 1 AS sign FROM new_events AS event
                     WHERE event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
                       AND event.block_position IS NOT NULL
                    UNION ALL
                    SELECT event.id, event.blockchain_id, -1 FROM old_events AS event
                     WHERE event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
                       AND event.block_position IS NOT NULL) AS counted
             GROUP BY 1, 2
            HAVING sum(counted.sign) <> 0) AS changed
     CROSS JOIN LATERAL (
           SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, effect.amount, effect.kind
             FROM public.chain_effects AS effect WHERE effect.event_id = changed.id
           OFFSET 0) AS effect
     WHERE effect.blockchain_id = changed.blockchain_id AND effect.kind IN ('balance_delta', 'fee')
     GROUP BY 1, 2, 3
     ORDER BY 1, 2, 3
    ON CONFLICT (blockchain_id, chain_asset_id, address) DO UPDATE SET confirmed = balance.confirmed + EXCLUDED.confirmed;
    RETURN NULL;
END;
$function$;

-- Only those triggers write a balance: any other write would part it from its effects.
CREATE FUNCTION public.reject_direct_chain_address_balance_write()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
AS $function$
BEGIN
    IF TG_OP = 'DELETE' OR pg_trigger_depth() < 2 THEN
        RAISE EXCEPTION 'a chain address balance is written only by the effects and events it sums'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$function$;

INSERT INTO public.chain_address_balances (blockchain_id, chain_asset_id, address, confirmed)
SELECT effect.blockchain_id, effect.chain_asset_id, effect.address, sum(effect.amount)
  FROM public.chain_effects AS effect
  JOIN public.chain_events AS event ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
 WHERE effect.kind IN ('balance_delta', 'fee') AND event.status = 'canonical'
   AND event.finality IN ('confirmed', 'finalized') AND event.block_position IS NOT NULL
 GROUP BY 1, 2, 3;

CREATE TRIGGER chain_effects_count_address_balances
    AFTER INSERT ON public.chain_effects REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.count_inserted_chain_address_balances();
CREATE TRIGGER chain_effects_uncount_address_balances
    AFTER DELETE ON public.chain_effects REFERENCING OLD TABLE AS deleted
    FOR EACH STATEMENT EXECUTE FUNCTION public.count_deleted_chain_address_balances();
CREATE TRIGGER chain_effects_move_address_balance
    AFTER UPDATE OF blockchain_id, event_id, chain_asset_id, address, amount, kind ON public.chain_effects
    FOR EACH ROW
    WHEN ((OLD.blockchain_id, OLD.event_id, OLD.chain_asset_id, OLD.address, OLD.amount, OLD.kind)
          IS DISTINCT FROM (NEW.blockchain_id, NEW.event_id, NEW.chain_asset_id, NEW.address, NEW.amount, NEW.kind))
    EXECUTE FUNCTION public.count_moved_chain_address_balance();
CREATE TRIGGER chain_events_count_address_balances
    AFTER UPDATE ON public.chain_events REFERENCING OLD TABLE AS old_events NEW TABLE AS new_events
    FOR EACH STATEMENT EXECUTE FUNCTION public.count_changed_chain_address_balances();
CREATE TRIGGER chain_address_balances_follow_effects
    BEFORE INSERT OR UPDATE OR DELETE ON public.chain_address_balances
    FOR EACH ROW EXECUTE FUNCTION public.reject_direct_chain_address_balance_write();

GRANT SELECT, INSERT, UPDATE ON public.chain_address_balances TO fiatless_runtime;

-- The ledger's count of each treasury, as the custody evaluation sums it: postings of its effects, of payouts and of
-- Counts, each with every reversal of it, and never a credited deposit gap's. Kept by the statements that post, so an
-- evaluation reads it by key and only the postings above its reading.
CREATE TABLE public.treasury_posted_balances (
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    posted numeric NOT NULL,
    PRIMARY KEY (blockchain_id, chain_asset_id)
);

-- Whether a root posting is one the treasury's count takes, whatever deposit gap it may credit: a payout's or a Count's,
-- or one of an effect at the network's treasury address (EVM effects store addresses lowercase, the main wallet EIP-55).
CREATE FUNCTION public.treasury_takes_root(source_type text, chain_effect_id uuid)
RETURNS boolean
LANGUAGE sql
STABLE
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
    SELECT source_type <> 'chain_effect' OR EXISTS (
        SELECT 1
          FROM public.chain_effects AS effect
          JOIN public.wallet_meta AS meta ON meta.blockchain_id = effect.blockchain_id
          JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
         WHERE effect.id = chain_effect_id
           AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(meta.main_wallet)
                                     ELSE meta.main_wallet END)
$function$;

-- A posting's root: itself, or the posting its chain of reversals reverses.
CREATE FUNCTION public.posting_root(posting_id uuid)
RETURNS uuid
LANGUAGE sql
STABLE
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
    WITH RECURSIVE up AS (
        SELECT posting.id, posting.reverses_posting_id
          FROM public.project_asset_postings AS posting WHERE posting.id = posting_id
        UNION ALL
        SELECT parent.id, parent.reverses_posting_id
          FROM up JOIN public.project_asset_postings AS parent ON parent.id = up.reverses_posting_id
    )
    SELECT up.id FROM up WHERE up.reverses_posting_id IS NULL
$function$;

-- The treasury's counts of the network (every network when NULL): its roots, each with every reversal after it.
CREATE FUNCTION public.treasury_posted_sums(network uuid)
RETURNS TABLE (blockchain_id uuid, chain_asset_id uuid, posted numeric)
LANGUAGE sql
STABLE
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
AS $function$
    WITH RECURSIVE roots AS (
        SELECT root.id, root.blockchain_id, root.chain_asset_id
          FROM public.project_asset_postings AS root
         WHERE (network IS NULL OR root.blockchain_id = network) AND root.reverses_posting_id IS NULL
           AND public.treasury_takes_root(root.source_type, root.chain_effect_id)
           AND NOT EXISTS (SELECT 1 FROM public.deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
    ), chain AS (
        SELECT roots.blockchain_id, roots.chain_asset_id, posting.id, posting.direction, posting.amount
          FROM roots JOIN public.project_asset_postings AS posting ON posting.id = roots.id
        UNION ALL
        SELECT chain.blockchain_id, chain.chain_asset_id, reversal.id, reversal.direction, reversal.amount
          FROM chain JOIN public.project_asset_postings AS reversal ON reversal.reverses_posting_id = chain.id
    )
    SELECT chain.blockchain_id, chain.chain_asset_id,
           sum(CASE chain.direction WHEN 'credit' THEN chain.amount ELSE -chain.amount END)
      FROM chain
     GROUP BY 1, 2
$function$;

-- A posting joins its root's count: a root the treasury takes, unless a deposit gap's credit (whose link comes later).
CREATE FUNCTION public.count_treasury_posted_balances()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    INSERT INTO public.treasury_posted_balances AS balance (blockchain_id, chain_asset_id, posted)
    SELECT root.blockchain_id, root.chain_asset_id,
           sum(CASE inserted.direction WHEN 'credit' THEN inserted.amount ELSE -inserted.amount END)
      FROM inserted
     -- A root is its own; only a reversal walks up its chain.
     CROSS JOIN LATERAL (
           SELECT root.id, root.blockchain_id, root.chain_asset_id, root.source_type, root.chain_effect_id
             FROM public.project_asset_postings AS root
            WHERE root.id = CASE WHEN inserted.reverses_posting_id IS NULL THEN inserted.id
                                 ELSE public.posting_root(inserted.reverses_posting_id) END
           OFFSET 0) AS root
     WHERE public.treasury_takes_root(root.source_type, root.chain_effect_id)
       AND NOT EXISTS (SELECT 1 FROM public.deposit_gap_incidents AS gap WHERE gap.posting_id = root.id)
     GROUP BY 1, 2
     ORDER BY 1, 2
    ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE SET posted = balance.posted + EXCLUDED.posted;
    RETURN NULL;
END;
$function$;

-- A credited gap's adjustment leaves the treasury's count, its reversals with it; credited is final, so it never returns.
CREATE FUNCTION public.uncount_credited_deposit_gap()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    INSERT INTO public.treasury_posted_balances AS balance (blockchain_id, chain_asset_id, posted)
    SELECT sums.blockchain_id, sums.chain_asset_id, sum(change.sign * sums.posted)
      FROM (SELECT NEW.posting_id AS id, -1 AS sign WHERE NEW.posting_id IS NOT NULL
            UNION ALL
            SELECT OLD.posting_id, 1 WHERE OLD.posting_id IS NOT NULL) AS change
     CROSS JOIN LATERAL (
           WITH RECURSIVE chain AS (
               SELECT root.blockchain_id, root.chain_asset_id, root.id, root.direction, root.amount
                 FROM public.project_asset_postings AS root
                WHERE root.id = change.id AND root.reverses_posting_id IS NULL
                  AND public.treasury_takes_root(root.source_type, root.chain_effect_id)
               UNION ALL
               SELECT chain.blockchain_id, chain.chain_asset_id, reversal.id, reversal.direction, reversal.amount
                 FROM chain JOIN public.project_asset_postings AS reversal ON reversal.reverses_posting_id = chain.id
           )
           SELECT chain.blockchain_id, chain.chain_asset_id,
                  sum(CASE chain.direction WHEN 'credit' THEN chain.amount ELSE -chain.amount END) AS posted
             FROM chain
            GROUP BY 1, 2) AS sums
     GROUP BY 1, 2
     ORDER BY 1, 2
    ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE SET posted = balance.posted + EXCLUDED.posted;
    RETURN NULL;
END;
$function$;

-- Every treasury count of the network from its postings: a treasury address that moved takes its effects with it.
CREATE FUNCTION public.recount_treasury_posted_balances(network uuid)
RETURNS void
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
AS $function$
BEGIN
    UPDATE public.treasury_posted_balances SET posted = 0 WHERE blockchain_id = network AND posted <> 0;
    INSERT INTO public.treasury_posted_balances AS balance (blockchain_id, chain_asset_id, posted)
    SELECT sums.blockchain_id, sums.chain_asset_id, sums.posted
      FROM public.treasury_posted_sums(network) AS sums
     ORDER BY 1, 2
    ON CONFLICT (blockchain_id, chain_asset_id) DO UPDATE SET posted = EXCLUDED.posted;
END;
$function$;

CREATE FUNCTION public.recount_treasury_of_changed_network()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
AS $function$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        PERFORM public.recount_treasury_posted_balances(OLD.blockchain_id);
    END IF;
    IF TG_OP = 'INSERT' OR (TG_OP = 'UPDATE' AND NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id) THEN
        PERFORM public.recount_treasury_posted_balances(NEW.blockchain_id);
    END IF;
    RETURN NULL;
END;
$function$;

-- Only those triggers write a count: any other write would part it from its postings.
CREATE FUNCTION public.reject_direct_treasury_posted_balance_write()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
AS $function$
BEGIN
    IF TG_OP = 'DELETE' OR pg_trigger_depth() < 2 THEN
        RAISE EXCEPTION 'a treasury posted balance is written only by the postings it sums'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$function$;

INSERT INTO public.treasury_posted_balances (blockchain_id, chain_asset_id, posted)
SELECT sums.blockchain_id, sums.chain_asset_id, sums.posted FROM public.treasury_posted_sums(NULL) AS sums;

CREATE TRIGGER project_asset_postings_treasury_balance
    AFTER INSERT ON public.project_asset_postings REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.count_treasury_posted_balances();
CREATE TRIGGER deposit_gap_incidents_uncount_treasury
    AFTER UPDATE OF posting_id ON public.deposit_gap_incidents
    FOR EACH ROW WHEN (OLD.posting_id IS DISTINCT FROM NEW.posting_id)
    EXECUTE FUNCTION public.uncount_credited_deposit_gap();
CREATE TRIGGER wallet_meta_recount_treasury
    AFTER INSERT OR DELETE ON public.wallet_meta
    FOR EACH ROW EXECUTE FUNCTION public.recount_treasury_of_changed_network();
CREATE TRIGGER wallet_meta_recount_moved_treasury
    AFTER UPDATE OF blockchain_id, main_wallet ON public.wallet_meta
    FOR EACH ROW
    WHEN (OLD.blockchain_id IS DISTINCT FROM NEW.blockchain_id OR OLD.main_wallet IS DISTINCT FROM NEW.main_wallet)
    EXECUTE FUNCTION public.recount_treasury_of_changed_network();
CREATE TRIGGER chain_runtime_identities_recount_treasury
    AFTER INSERT OR DELETE ON public.chain_runtime_identities
    FOR EACH ROW EXECUTE FUNCTION public.recount_treasury_of_changed_network();
CREATE TRIGGER chain_runtime_identities_recount_moved_treasury
    AFTER UPDATE OF blockchain_id, namespace ON public.chain_runtime_identities
    FOR EACH ROW
    WHEN (OLD.blockchain_id IS DISTINCT FROM NEW.blockchain_id OR OLD.namespace IS DISTINCT FROM NEW.namespace)
    EXECUTE FUNCTION public.recount_treasury_of_changed_network();
CREATE TRIGGER treasury_posted_balances_follow_postings
    BEFORE INSERT OR UPDATE OR DELETE ON public.treasury_posted_balances
    FOR EACH ROW EXECUTE FUNCTION public.reject_direct_treasury_posted_balance_write();

GRANT SELECT, INSERT, UPDATE ON public.treasury_posted_balances TO fiatless_runtime;
GRANT EXECUTE ON FUNCTION public.treasury_takes_root(text, uuid), public.posting_root(uuid),
    public.treasury_posted_sums(uuid), public.recount_treasury_posted_balances(uuid) TO fiatless_runtime;

-- The confirmed deposit credits of swept assets no sweep has handled yet, as the /metrics unswept gauge reads them: a
-- credit leaves once a sweep enrolled after it confirmed settled (unless the chain failed it) or found the wallet below
-- its policy. Kept by the statements that write credits, their events and transactions, sweeps and policies, so the
-- gauge reads each asset's oldest by index instead of every credit of the week.
CREATE TABLE public.unswept_deposit_credits (
    chain_effect_id uuid PRIMARY KEY,
    blockchain_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    deposit_wallet_id uuid NOT NULL,
    confirmed_at timestamptz NOT NULL,
    credited_at timestamptz NOT NULL
);
CREATE INDEX idx_unswept_deposit_credits_oldest
    ON public.unswept_deposit_credits (chain_asset_id, confirmed_at) INCLUDE (credited_at);
CREATE INDEX idx_unswept_deposit_credits_wallet
    ON public.unswept_deposit_credits (deposit_wallet_id, chain_asset_id, confirmed_at);

-- Whether a sweep item is a verdict on its wallet's earlier credits.
CREATE FUNCTION public.sweep_item_handles_credits(item_id uuid)
RETURNS boolean
LANGUAGE sql
STABLE
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
    SELECT COALESCE(bool_or(
               item.status = 'settled' AND NOT EXISTS (
                   SELECT 1 FROM public.evm_sweep_leg_executions AS failed
                    WHERE failed.evm_sweep_item_id = item.id
                      AND failed.attention_reason_code = 'protocol_execution_failed')
               OR item.skip_reason_code IN ('zero_balance', 'below_threshold')), FALSE)
      FROM public.evm_sweep_items AS item WHERE item.id = item_id
$function$;

-- Sets the credits among effect_ids that are owed a sweep, by key, and drops the rest.
CREATE FUNCTION public.refresh_unswept_deposit_credits(effect_ids uuid[])
RETURNS void
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    DELETE FROM public.unswept_deposit_credits AS credit WHERE credit.chain_effect_id = ANY (effect_ids);
    INSERT INTO public.unswept_deposit_credits (
        chain_effect_id, blockchain_id, chain_asset_id, deposit_wallet_id, confirmed_at, credited_at)
    SELECT credit.id, credit.blockchain_id, credit.chain_asset_id, deposit.id, chain_tx.confirmed_at, credit.created_at
      FROM unnest(effect_ids) AS owed(id)
     CROSS JOIN LATERAL (
           SELECT credit.id, credit.blockchain_id, credit.chain_asset_id, credit.wallet_id, credit.event_id,
                  credit.created_at
             FROM public.chain_effects AS credit
            WHERE credit.id = owed.id AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta'
              AND credit.amount > 0
           OFFSET 0) AS credit
     CROSS JOIN LATERAL (
           SELECT deposit.id FROM public.deposit_wallets AS deposit WHERE deposit.wallet_id = credit.wallet_id
           OFFSET 0) AS deposit
     -- Each by its key alone (OFFSET 0): stale statistics otherwise read every confirmed transaction of the network,
     -- or every event of it, once per credit.
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.chain_transaction_id, event.status, event.finality
             FROM public.chain_events AS event WHERE event.id = credit.event_id
           OFFSET 0) AS event
     CROSS JOIN LATERAL (
           SELECT chain_tx.blockchain_id, chain_tx.state, chain_tx.confirmed_at
             FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id
           OFFSET 0) AS chain_tx
     WHERE event.blockchain_id = credit.blockchain_id
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND chain_tx.blockchain_id = event.blockchain_id AND chain_tx.state = 'confirmed'
       AND EXISTS (SELECT 1 FROM public.chain_sweep_policies AS policy WHERE policy.chain_asset_id = credit.chain_asset_id)
       -- The wallet's items by index alone: as an anti-join, a plan sized for thousands of credits read every item
       -- of every wallet once per credit and asked each whether it is a verdict.
       AND NOT EXISTS (
           SELECT 1
             FROM (SELECT item.id, item.created_at FROM public.evm_sweep_items AS item
                    WHERE item.deposit_wallet_id = deposit.id AND item.chain_asset_id = credit.chain_asset_id
                   OFFSET 0) AS item
            WHERE item.created_at > chain_tx.confirmed_at AND public.sweep_item_handles_credits(item.id))
    ON CONFLICT (chain_effect_id) DO NOTHING;
END;
$function$;

-- A wallet's credits of the gauge's week, set again: a verdict that no longer holds owes them once more.
CREATE FUNCTION public.refresh_unswept_deposit_pair(deposit uuid, asset uuid)
RETURNS void
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    DELETE FROM public.unswept_deposit_credits AS credit
     WHERE credit.deposit_wallet_id = deposit AND credit.chain_asset_id = asset;
    -- The wallet's credits by its key alone: ANDed with the asset or the week, stale statistics read the asset's history.
    PERFORM public.refresh_unswept_deposit_credits(ARRAY(
        SELECT credit.id
          FROM public.deposit_wallets AS wallet
         CROSS JOIN LATERAL (
               SELECT credit.id, credit.chain_asset_id, credit.created_at
                 FROM public.chain_effects AS credit WHERE credit.wallet_id = wallet.wallet_id
               OFFSET 0) AS credit
         WHERE wallet.id = deposit AND credit.chain_asset_id = asset AND credit.created_at > now() - interval '7 days'));
END;
$function$;

CREATE FUNCTION public.owe_inserted_deposit_credits()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
DECLARE
    owed uuid[];
BEGIN
    SELECT array_agg(credit.id) INTO owed
      FROM inserted AS credit
     WHERE credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0;
    IF owed IS NOT NULL THEN
        PERFORM public.refresh_unswept_deposit_credits(owed);
    END IF;
    RETURN NULL;
END;
$function$;

-- The naming trigger's wallet, or any other change of what a credit is.
CREATE FUNCTION public.owe_changed_deposit_credits()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
DECLARE
    owed uuid[];
BEGIN
    SELECT array_agg(DISTINCT changed.id) INTO owed
      FROM (SELECT version.id
              FROM (SELECT credit.id, credit.wallet_id, credit.kind, credit.amount, credit.event_id,
                           credit.chain_asset_id, credit.blockchain_id, credit.created_at, 1 AS sign
                      FROM new_effects AS credit
                    UNION ALL
                    SELECT credit.id, credit.wallet_id, credit.kind, credit.amount, credit.event_id,
                           credit.chain_asset_id, credit.blockchain_id, credit.created_at, -1
                      FROM old_effects AS credit) AS version
             GROUP BY version.id, version.wallet_id, version.kind, version.amount, version.event_id,
                      version.chain_asset_id, version.blockchain_id, version.created_at
            HAVING sum(version.sign) <> 0) AS changed;
    IF owed IS NOT NULL THEN
        PERFORM public.refresh_unswept_deposit_credits(owed);
    END IF;
    RETURN NULL;
END;
$function$;

CREATE FUNCTION public.forget_deleted_deposit_credits()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    DELETE FROM public.unswept_deposit_credits AS credit
     WHERE credit.chain_effect_id IN (SELECT deleted.id FROM deleted);
    RETURN NULL;
END;
$function$;

-- An event that starts or stops counting, a confirmation or a reorg, sets its credits again.
CREATE FUNCTION public.owe_credits_of_changed_events()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
DECLARE
    owed uuid[];
BEGIN
    SELECT array_agg(credit.id) INTO owed
      FROM (SELECT changed.id, changed.status, changed.finality, changed.chain_transaction_id
              FROM (SELECT event.id, event.status, event.finality, event.chain_transaction_id, event.blockchain_id,
                           1 AS sign
                      FROM new_events AS event
                    UNION ALL
                    SELECT event.id, event.status, event.finality, event.chain_transaction_id, event.blockchain_id, -1
                      FROM old_events AS event) AS changed
             GROUP BY changed.id, changed.status, changed.finality, changed.chain_transaction_id, changed.blockchain_id
            HAVING sum(changed.sign) = 1) AS now_event
     CROSS JOIN LATERAL (
           SELECT credit.id, credit.wallet_id, credit.kind, credit.amount
             FROM public.chain_effects AS credit WHERE credit.event_id = now_event.id
           OFFSET 0) AS credit
     WHERE credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0
       -- Only a credit that may be owed now or that the list holds: a confirmation writes the transaction and its
       -- events, and the first of them finds the other not confirmed yet.
       AND (now_event.status = 'canonical' AND now_event.finality IN ('confirmed', 'finalized')
            AND EXISTS (SELECT 1
                          FROM (SELECT chain_tx.state FROM public.chain_transactions AS chain_tx
                                 WHERE chain_tx.id = now_event.chain_transaction_id
                                OFFSET 0) AS chain_tx
                         WHERE chain_tx.state = 'confirmed')
            OR EXISTS (SELECT 1 FROM public.unswept_deposit_credits AS kept WHERE kept.chain_effect_id = credit.id));
    IF owed IS NOT NULL THEN
        PERFORM public.refresh_unswept_deposit_credits(owed);
    END IF;
    RETURN NULL;
END;
$function$;

CREATE FUNCTION public.owe_credits_of_changed_transaction()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    PERFORM public.refresh_unswept_deposit_credits(ARRAY(
        SELECT credit.id
          FROM public.chain_events AS event
         CROSS JOIN LATERAL (
               SELECT credit.id, credit.wallet_id, credit.kind, credit.amount
                 FROM public.chain_effects AS credit WHERE credit.event_id = event.id
               OFFSET 0) AS credit
         WHERE event.chain_transaction_id = NEW.id
           AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta' AND credit.amount > 0
           -- Only a credit that may be owed now or that the list holds, as the events' trigger reads them.
           AND (NEW.state = 'confirmed' AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
                OR EXISTS (SELECT 1 FROM public.unswept_deposit_credits AS kept WHERE kept.chain_effect_id = credit.id))));
    RETURN NULL;
END;
$function$;

-- A deposit wallet linked, unlinked or gone: its credits of the week are set again, and a gone one's dropped.
CREATE FUNCTION public.owe_credits_of_changed_deposit_wallet()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        DELETE FROM public.unswept_deposit_credits AS credit WHERE credit.deposit_wallet_id = OLD.id;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        PERFORM public.refresh_unswept_deposit_credits(ARRAY(
            SELECT credit.id
              FROM (SELECT credit.id, credit.created_at FROM public.chain_effects AS credit
                     WHERE credit.wallet_id = NEW.wallet_id
                    OFFSET 0) AS credit
             WHERE credit.created_at > now() - interval '7 days'));
    END IF;
    RETURN NULL;
END;
$function$;

-- A verdict drops the credits it handles by index; one that stops being a verdict owes its wallet's week again.
CREATE FUNCTION public.settle_credits_of_changed_sweep_item()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
DECLARE
    handled boolean := public.sweep_item_handles_credits(NEW.id);
BEGIN
    IF TG_OP = 'UPDATE' AND (
           (OLD.deposit_wallet_id, OLD.chain_asset_id, OLD.created_at)
           IS DISTINCT FROM (NEW.deposit_wallet_id, NEW.chain_asset_id, NEW.created_at)
           OR NOT handled AND (OLD.status = 'settled' OR OLD.skip_reason_code IN ('zero_balance', 'below_threshold'))) THEN
        PERFORM public.refresh_unswept_deposit_pair(OLD.deposit_wallet_id, OLD.chain_asset_id);
        PERFORM public.refresh_unswept_deposit_pair(NEW.deposit_wallet_id, NEW.chain_asset_id);
    ELSIF handled THEN
        DELETE FROM public.unswept_deposit_credits AS credit
         WHERE credit.deposit_wallet_id = NEW.deposit_wallet_id AND credit.chain_asset_id = NEW.chain_asset_id
           AND credit.confirmed_at < NEW.created_at;
    END IF;
    RETURN NULL;
END;
$function$;

-- A leg the chain failed unmakes its settled item's verdict, and its resolution remakes it.
CREATE FUNCTION public.settle_credits_of_changed_sweep_leg()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
DECLARE
    item public.evm_sweep_items%ROWTYPE;
BEGIN
    SELECT * INTO item FROM public.evm_sweep_items WHERE id = NEW.evm_sweep_item_id;
    IF item.status <> 'settled' THEN
        RETURN NULL;
    END IF;
    IF public.sweep_item_handles_credits(item.id) THEN
        DELETE FROM public.unswept_deposit_credits AS credit
         WHERE credit.deposit_wallet_id = item.deposit_wallet_id AND credit.chain_asset_id = item.chain_asset_id
           AND credit.confirmed_at < item.created_at;
    ELSE
        PERFORM public.refresh_unswept_deposit_pair(item.deposit_wallet_id, item.chain_asset_id);
    END IF;
    RETURN NULL;
END;
$function$;

-- A policy set owes its asset's credits of the week; one removed owes none.
CREATE FUNCTION public.owe_credits_of_changed_sweep_policy()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        DELETE FROM public.unswept_deposit_credits AS credit WHERE credit.chain_asset_id = OLD.chain_asset_id;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        -- The week's credits by their index, the asset outside: inside, stale statistics read the asset's history.
        PERFORM public.refresh_unswept_deposit_credits(ARRAY(
            SELECT credit.id
              FROM (SELECT credit.id, credit.chain_asset_id FROM public.chain_effects AS credit
                     WHERE credit.created_at > now() - interval '7 days' AND credit.wallet_id IS NOT NULL
                       AND credit.kind = 'balance_delta' AND credit.amount > 0
                    OFFSET 0) AS credit
             WHERE credit.chain_asset_id = NEW.chain_asset_id));
    END IF;
    RETURN NULL;
END;
$function$;

-- Only those triggers write a credit owed.
CREATE FUNCTION public.reject_direct_unswept_deposit_credit_write()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
AS $function$
BEGIN
    IF pg_trigger_depth() < 2 THEN
        RAISE EXCEPTION 'an unswept deposit credit is written only by the credits, sweeps and policies it follows'
            USING ERRCODE = '55000';
    END IF;
    RETURN CASE TG_OP WHEN 'DELETE' THEN OLD ELSE NEW END;
END;
$function$;

-- The gauge's week, as it read it before this migration.
SELECT public.refresh_unswept_deposit_credits(ARRAY(
    SELECT credit.id FROM public.chain_effects AS credit
     WHERE credit.created_at > now() - interval '7 days' AND credit.wallet_id IS NOT NULL
       AND credit.kind = 'balance_delta' AND credit.amount > 0));

CREATE TRIGGER chain_effects_owe_deposit_credits
    AFTER INSERT ON public.chain_effects REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.owe_inserted_deposit_credits();
CREATE TRIGGER chain_effects_owe_changed_deposit_credits
    AFTER UPDATE ON public.chain_effects REFERENCING OLD TABLE AS old_effects NEW TABLE AS new_effects
    FOR EACH STATEMENT EXECUTE FUNCTION public.owe_changed_deposit_credits();
CREATE TRIGGER chain_effects_forget_deposit_credits
    AFTER DELETE ON public.chain_effects REFERENCING OLD TABLE AS deleted
    FOR EACH STATEMENT EXECUTE FUNCTION public.forget_deleted_deposit_credits();
CREATE TRIGGER chain_events_owe_deposit_credits
    AFTER UPDATE ON public.chain_events REFERENCING OLD TABLE AS old_events NEW TABLE AS new_events
    FOR EACH STATEMENT EXECUTE FUNCTION public.owe_credits_of_changed_events();
CREATE TRIGGER chain_transactions_owe_deposit_credits
    AFTER UPDATE OF state, confirmed_at, blockchain_id ON public.chain_transactions
    FOR EACH ROW
    WHEN ((OLD.state, OLD.confirmed_at, OLD.blockchain_id) IS DISTINCT FROM (NEW.state, NEW.confirmed_at, NEW.blockchain_id))
    EXECUTE FUNCTION public.owe_credits_of_changed_transaction();
CREATE TRIGGER deposit_wallets_owe_deposit_credits
    AFTER INSERT OR DELETE ON public.deposit_wallets
    FOR EACH ROW EXECUTE FUNCTION public.owe_credits_of_changed_deposit_wallet();
CREATE TRIGGER deposit_wallets_owe_relinked_deposit_credits
    AFTER UPDATE OF wallet_id ON public.deposit_wallets
    FOR EACH ROW WHEN (OLD.wallet_id IS DISTINCT FROM NEW.wallet_id)
    EXECUTE FUNCTION public.owe_credits_of_changed_deposit_wallet();
CREATE TRIGGER evm_sweep_items_settle_deposit_credits
    AFTER INSERT ON public.evm_sweep_items
    FOR EACH ROW EXECUTE FUNCTION public.settle_credits_of_changed_sweep_item();
CREATE TRIGGER evm_sweep_items_settle_changed_deposit_credits
    AFTER UPDATE OF status, skip_reason_code, created_at, deposit_wallet_id, chain_asset_id ON public.evm_sweep_items
    FOR EACH ROW
    WHEN ((OLD.status, OLD.skip_reason_code, OLD.created_at, OLD.deposit_wallet_id, OLD.chain_asset_id)
          IS DISTINCT FROM (NEW.status, NEW.skip_reason_code, NEW.created_at, NEW.deposit_wallet_id, NEW.chain_asset_id))
    EXECUTE FUNCTION public.settle_credits_of_changed_sweep_item();
CREATE TRIGGER evm_sweep_leg_executions_settle_deposit_credits
    AFTER INSERT ON public.evm_sweep_leg_executions
    FOR EACH ROW WHEN (NEW.attention_reason_code = 'protocol_execution_failed')
    EXECUTE FUNCTION public.settle_credits_of_changed_sweep_leg();
CREATE TRIGGER evm_sweep_leg_executions_settle_changed_deposit_credits
    AFTER UPDATE OF attention_reason_code ON public.evm_sweep_leg_executions
    FOR EACH ROW
    WHEN ((OLD.attention_reason_code = 'protocol_execution_failed')
          IS DISTINCT FROM (NEW.attention_reason_code = 'protocol_execution_failed'))
    EXECUTE FUNCTION public.settle_credits_of_changed_sweep_leg();
CREATE TRIGGER chain_sweep_policies_owe_deposit_credits
    AFTER INSERT OR DELETE ON public.chain_sweep_policies
    FOR EACH ROW EXECUTE FUNCTION public.owe_credits_of_changed_sweep_policy();
CREATE TRIGGER chain_sweep_policies_owe_moved_deposit_credits
    AFTER UPDATE OF chain_asset_id ON public.chain_sweep_policies
    FOR EACH ROW WHEN (OLD.chain_asset_id IS DISTINCT FROM NEW.chain_asset_id)
    EXECUTE FUNCTION public.owe_credits_of_changed_sweep_policy();
CREATE TRIGGER unswept_deposit_credits_follow_credits
    BEFORE INSERT OR UPDATE OR DELETE ON public.unswept_deposit_credits
    FOR EACH ROW EXECUTE FUNCTION public.reject_direct_unswept_deposit_credit_write();

GRANT SELECT, INSERT, UPDATE, DELETE ON public.unswept_deposit_credits TO fiatless_runtime;
GRANT EXECUTE ON FUNCTION public.sweep_item_handles_credits(uuid), public.refresh_unswept_deposit_credits(uuid[]),
    public.refresh_unswept_deposit_pair(uuid, uuid) TO fiatless_runtime;

COMMIT;
