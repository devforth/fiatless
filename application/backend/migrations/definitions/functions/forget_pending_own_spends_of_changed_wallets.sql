-- Rule: a pending transaction's kept own-spend verdicts go when a wallet comes, goes or moves at an address it names
--   as its sender or holds an effect at, or when its network's family or wallet root changes.
-- Mechanism: kept total, per statement on wallets' inserts and deletes, per row on a moved wallet, a moved wallet
--   root and a runtime identity. A fresh address costs a probe per asset and locks nothing. A transaction a batch is
--   writing at that moment, for the first time or again after a rewind, is not seen: it keeps the verdict its batch
--   judged until it confirms. It runs with JIT and sequential scans off (definitions/README.md, Planner settings).
-- Without it: a payment our own wallet sent could be listed as a customer's while it is pending.
CREATE OR REPLACE FUNCTION public.forget_pending_own_spends_of_changed_wallets() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
DECLARE
    addresses text[];
    networks uuid[];
    touched uuid[];
BEGIN
    IF TG_TABLE_NAME <> 'wallets' THEN
        SELECT array_agg(payment.id) INTO touched
          FROM (SELECT CASE WHEN TG_OP <> 'INSERT' THEN OLD.blockchain_id END AS blockchain_id
                UNION
                SELECT CASE WHEN TG_OP <> 'DELETE' THEN NEW.blockchain_id END) AS changed
         CROSS JOIN LATERAL (
               SELECT payment.id FROM public.chain_transactions AS payment
                WHERE payment.blockchain_id = changed.blockchain_id AND payment.state IN ('detected', 'confirming')
               OFFSET 0) AS payment;
    ELSE
        IF TG_LEVEL = 'ROW' THEN
            SELECT array_agg(ours.address), array_agg(meta.blockchain_id) INTO addresses, networks
              FROM (SELECT OLD.address AS address, OLD.meta_id AS meta_id
                    UNION
                    SELECT NEW.address, NEW.meta_id) AS ours
              JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id;
        ELSIF TG_OP = 'INSERT' THEN
            SELECT array_agg(ours.address), array_agg(meta.blockchain_id) INTO addresses, networks
              FROM inserted AS ours JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id;
        ELSE
            SELECT array_agg(ours.address), array_agg(meta.blockchain_id) INTO addresses, networks
              FROM deleted AS ours JOIN public.wallet_meta AS meta ON meta.id = ours.meta_id;
        END IF;
        -- Only the transactions that name an address: its sender by the pending-sender index, an effect at it by the
        -- asset's address index, then the event and the transaction by key.
        SELECT array_agg(DISTINCT named.id) INTO touched
          FROM (SELECT payment.id
                  FROM unnest(addresses, networks) AS ours (address, blockchain_id)
                 CROSS JOIN LATERAL (
                       SELECT payment.id FROM public.chain_transactions AS payment
                        WHERE payment.blockchain_id = ours.blockchain_id
                          AND payment.state IN ('detected', 'confirming') AND payment.sender_address IS NOT NULL
                          AND lower(payment.sender_address) = lower(ours.address)
                       OFFSET 0) AS payment
                UNION ALL
                SELECT payment.id
                  FROM (SELECT DISTINCT event.chain_transaction_id
                          FROM unnest(addresses, networks) AS ours (address, blockchain_id)
                          JOIN public.chain_assets AS asset ON asset.blockchain_id = ours.blockchain_id
                         CROSS JOIN LATERAL (
                               SELECT effect.event_id FROM public.chain_effects AS effect
                                WHERE effect.chain_asset_id = asset.id
                                  AND effect.address IN (ours.address, lower(ours.address))
                               OFFSET 0) AS effect
                         CROSS JOIN LATERAL (
                               SELECT event.chain_transaction_id FROM public.chain_events AS event
                                WHERE event.id = effect.event_id
                               OFFSET 0) AS event) AS event
                 CROSS JOIN LATERAL (
                       SELECT payment.id, payment.state FROM public.chain_transactions AS payment
                        WHERE payment.id = event.chain_transaction_id
                       OFFSET 0) AS payment
                 WHERE payment.state IN ('detected', 'confirming')) AS named;
    END IF;
    IF touched IS NOT NULL THEN
        PERFORM public.forget_pending_own_spends(touched);
    END IF;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.forget_pending_own_spends_of_changed_wallets() IS
    'Rule: a pending transaction''s kept own-spend verdicts go when a wallet comes, goes or moves at an address it '
    'names as its sender or holds an effect at, or when its network''s family or wallet root changes. Mechanism: '
    'kept total, per statement on wallets'' inserts and deletes, per row on a moved wallet, a moved wallet root and a '
    'runtime identity. A fresh address costs a probe per asset and locks nothing. A transaction a batch is writing at '
    'that moment, for the first time or again after a rewind, is not seen: it keeps the verdict its batch judged until '
    'it confirms. It runs with JIT and sequential scans off (definitions/README.md, Planner settings). Without it: a '
    'payment our own wallet sent could be listed as a customer''s while it is pending.';

REVOKE ALL ON FUNCTION public.forget_pending_own_spends_of_changed_wallets() FROM PUBLIC;

-- Rule: a pending transaction's kept own-spend verdicts go when a wallet comes at an address it names as its sender or
--   holds an effect at.
-- Mechanism: kept total: AFTER INSERT statement trigger running forget_pending_own_spends_of_changed_wallets.
-- Without it: a payment our own wallet sent could be listed as a customer's while it is pending.
CREATE OR REPLACE TRIGGER wallets_forget_pending_own_spends AFTER INSERT ON public.wallets REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.forget_pending_own_spends_of_changed_wallets();
COMMENT ON TRIGGER wallets_forget_pending_own_spends ON public.wallets IS
    'Rule: a pending transaction''s kept own-spend verdicts go when a wallet comes at an address it names as its '
    'sender or holds an effect at. Mechanism: kept total: AFTER INSERT statement trigger running '
    'forget_pending_own_spends_of_changed_wallets. Without it: a payment our own wallet sent could be listed as a '
    'customer''s while it is pending.';

-- Rule: a pending transaction's kept own-spend verdicts go when a wallet goes from an address it names as its sender
--   or holds an effect at.
-- Mechanism: kept total: AFTER DELETE statement trigger running forget_pending_own_spends_of_changed_wallets.
-- Without it: a payment from a wallet that is no longer ours would stay hidden while it is pending.
CREATE OR REPLACE TRIGGER wallets_forget_deleted_pending_own_spends AFTER DELETE ON public.wallets REFERENCING OLD TABLE AS deleted FOR EACH STATEMENT EXECUTE FUNCTION public.forget_pending_own_spends_of_changed_wallets();
COMMENT ON TRIGGER wallets_forget_deleted_pending_own_spends ON public.wallets IS
    'Rule: a pending transaction''s kept own-spend verdicts go when a wallet goes from an address it names as its '
    'sender or holds an effect at. Mechanism: kept total: AFTER DELETE statement trigger running '
    'forget_pending_own_spends_of_changed_wallets. Without it: a payment from a wallet that is no longer ours would '
    'stay hidden while it is pending.';

-- Rule: a pending transaction's kept own-spend verdicts go when a wallet moves to or from an address it names as its
--   sender or holds an effect at.
-- Mechanism: kept total: AFTER UPDATE OF id, address, meta_id row trigger, when one of them changed, running
--   forget_pending_own_spends_of_changed_wallets.
-- Without it: a treasury re-bind would leave its pending payments judged by the old address.
CREATE OR REPLACE TRIGGER wallets_forget_moved_pending_own_spends AFTER UPDATE OF id, address, meta_id ON public.wallets FOR EACH ROW WHEN (((old.id, old.address, old.meta_id) IS DISTINCT FROM (new.id, new.address, new.meta_id))) EXECUTE FUNCTION public.forget_pending_own_spends_of_changed_wallets();
COMMENT ON TRIGGER wallets_forget_moved_pending_own_spends ON public.wallets IS
    'Rule: a pending transaction''s kept own-spend verdicts go when a wallet moves to or from an address it names as '
    'its sender or holds an effect at. Mechanism: kept total: AFTER UPDATE OF id, address, meta_id row trigger, when '
    'one of them changed, running forget_pending_own_spends_of_changed_wallets. Without it: a treasury re-bind would '
    'leave its pending payments judged by the old address.';

-- Rule: a network's pending transactions lose their kept own-spend verdicts when a wallet root moves to or from it.
-- Mechanism: kept total: AFTER UPDATE OF blockchain_id row trigger, when it changed, running
--   forget_pending_own_spends_of_changed_wallets.
-- Without it: a network's pending payments would stay judged by wallets it no longer has.
CREATE OR REPLACE TRIGGER wallet_meta_forget_pending_own_spends AFTER UPDATE OF blockchain_id ON public.wallet_meta FOR EACH ROW WHEN ((old.blockchain_id IS DISTINCT FROM new.blockchain_id)) EXECUTE FUNCTION public.forget_pending_own_spends_of_changed_wallets();
COMMENT ON TRIGGER wallet_meta_forget_pending_own_spends ON public.wallet_meta IS
    'Rule: a network''s pending transactions lose their kept own-spend verdicts when a wallet root moves to or from '
    'it. Mechanism: kept total: AFTER UPDATE OF blockchain_id row trigger, when it changed, running '
    'forget_pending_own_spends_of_changed_wallets. Without it: a network''s pending payments would stay judged by '
    'wallets it no longer has.';

-- Rule: a network's pending transactions lose their kept own-spend verdicts when its runtime identity, which names its
--   family, comes, goes or changes.
-- Mechanism: kept total: AFTER INSERT, DELETE or UPDATE row trigger running forget_pending_own_spends_of_changed_wallets.
-- Without it: an EVM network's pending payments would stay judged without its case-blind address match.
CREATE OR REPLACE TRIGGER chain_runtime_identities_forget_pending_own_spends AFTER INSERT OR DELETE OR UPDATE ON public.chain_runtime_identities FOR EACH ROW EXECUTE FUNCTION public.forget_pending_own_spends_of_changed_wallets();
COMMENT ON TRIGGER chain_runtime_identities_forget_pending_own_spends ON public.chain_runtime_identities IS
    'Rule: a network''s pending transactions lose their kept own-spend verdicts when its runtime identity, which '
    'names its family, comes, goes or changes. Mechanism: kept total: AFTER INSERT, DELETE or UPDATE row trigger '
    'running forget_pending_own_spends_of_changed_wallets. Without it: an EVM network''s pending payments would stay '
    'judged without its case-blind address match.';
