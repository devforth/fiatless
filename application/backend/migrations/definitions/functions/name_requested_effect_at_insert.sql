-- Rule: a new effect at an active deposit address is linked to its wallet and its transaction gets the deposit
--   role, when the deposit accepts the effect's asset, as the writer would link it.
-- Mechanism: advisory lock (shared) per deposit and asset, the key a request for the asset takes, before reading
--   what the deposit accepts.
-- Without it: a deposit the writer missed would never be credited, or one to an asset it refused would be.
CREATE OR REPLACE FUNCTION public.name_requested_effect_at_insert() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    effects uuid[];
    deposits uuid[];
    wallet_ids uuid[];
    assets uuid[];
    named uuid[];
    owners uuid[];
BEGIN
    -- As the writer's resolveWallet matches: one wallet per address on a network (uq_wallet_meta_blockchain). Each
    -- effect finds its wallet by address, then its deposit by wallet; OFFSET 0 keeps the planner from scanning the
    -- network's active deposits once per effect instead.
    SELECT array_agg(effect.id), array_agg(deposit.id), array_agg(deposit.wallet_id), array_agg(effect.chain_asset_id)
      INTO effects, deposits, wallet_ids, assets
      FROM inserted AS effect
     CROSS JOIN LATERAL (
            SELECT wallet.id, wallet.meta_id, false AS folded
              FROM public.wallets AS wallet
             WHERE wallet.address = effect.address
               AND NOT EXISTS (SELECT 1 FROM public.chain_runtime_identities AS runtime
                                WHERE runtime.blockchain_id = effect.blockchain_id AND runtime.namespace = 'eip155')
            UNION ALL
            SELECT wallet.id, wallet.meta_id, true
              FROM public.wallets AS wallet
             WHERE lower(btrim(wallet.address)) = effect.address
               AND EXISTS (SELECT 1 FROM public.chain_runtime_identities AS runtime
                            WHERE runtime.blockchain_id = effect.blockchain_id AND runtime.namespace = 'eip155')
           ) AS wallet
     CROSS JOIN LATERAL (SELECT deposit.id, deposit.wallet_id, deposit.blockchain_id, deposit.status, deposit.address
                           FROM public.deposit_wallets AS deposit WHERE deposit.wallet_id = wallet.id OFFSET 0) AS deposit
      JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
     WHERE effect.wallet_id IS NULL AND meta.blockchain_id = effect.blockchain_id
       AND deposit.blockchain_id = meta.blockchain_id AND deposit.status = 'active'
       AND CASE WHEN wallet.folded THEN lower(btrim(deposit.address)) ELSE deposit.address END = effect.address;
    IF effects IS NULL THEN
        RETURN NULL;
    END IF;
    PERFORM pg_advisory_xact_lock_shared(naming.key)
       FROM (SELECT DISTINCT public.unrequested_arrival_naming_key(held.deposit_wallet_id, held.chain_asset_id) AS key
               FROM unnest(deposits, assets) AS held(deposit_wallet_id, chain_asset_id)
              ORDER BY 1) AS naming;
    -- Read after the locks, so a decision requesting the asset there has committed.
    SELECT array_agg(held.effect_id), array_agg(held.wallet_id) INTO named, owners
      FROM unnest(effects, deposits, wallet_ids, assets) AS held(effect_id, deposit_wallet_id, wallet_id, chain_asset_id)
     WHERE EXISTS (SELECT 1 FROM public.deposit_wallet_accepted_assets AS requested
                    WHERE requested.deposit_wallet_id = held.deposit_wallet_id
                      AND requested.chain_asset_id = held.chain_asset_id);
    IF named IS NULL THEN
        RETURN NULL;
    END IF;
    WITH renamed AS (
        UPDATE public.chain_effects AS effect SET wallet_id = owner.wallet_id
          FROM unnest(named, owners) AS owner(effect_id, wallet_id)
         WHERE effect.id = ANY (named) AND effect.id = owner.effect_id AND effect.wallet_id IS NULL
        RETURNING effect.event_id
    )
    -- As the writer does for an owned effect: without it the credit is never posted.
    INSERT INTO public.ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
    SELECT DISTINCT event.chain_transaction_id, event.blockchain_id, 'deposit'
      FROM renamed JOIN public.chain_events AS event ON event.id = renamed.event_id
     WHERE event.chain_transaction_id IS NOT NULL
    ON CONFLICT (chain_transaction_id, role) DO NOTHING;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.name_requested_effect_at_insert() IS
    'Rule: a new effect at an active deposit address is linked to its wallet and its transaction gets the deposit '
    'role, when the deposit accepts the effect''s asset, as the writer would link it. Mechanism: advisory lock '
    '(shared) per deposit and asset, the key a request for the asset takes, before reading what the deposit '
    'accepts. Without it: a deposit the writer missed would never be credited, or one to an asset it refused would '
    'be.';

REVOKE ALL ON FUNCTION public.name_requested_effect_at_insert() FROM PUBLIC;

-- Rule: a new effect at an active deposit address is linked to its wallet and its transaction gets the deposit
--   role, when the deposit accepts the effect's asset, as the writer would link it.
-- Mechanism: advisory lock: AFTER INSERT statement trigger running name_requested_effect_at_insert.
-- Without it: a deposit the writer missed would never be credited, or one to an asset it refused would be.
CREATE OR REPLACE TRIGGER chain_effects_name_requested_wallet AFTER INSERT ON public.chain_effects REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.name_requested_effect_at_insert();
COMMENT ON TRIGGER chain_effects_name_requested_wallet ON public.chain_effects IS
    'Rule: a new effect at an active deposit address is linked to its wallet and its transaction gets the deposit '
    'role, when the deposit accepts the effect''s asset, as the writer would link it. Mechanism: advisory lock: '
    'AFTER INSERT statement trigger running name_requested_effect_at_insert. Without it: a deposit the writer '
    'missed would never be credited, or one to an asset it refused would be.';
