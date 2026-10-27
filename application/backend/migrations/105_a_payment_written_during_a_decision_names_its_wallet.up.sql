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

-- The lock an accept or a gap credit holds while it requests an asset at a deposit address.
CREATE FUNCTION public.unrequested_arrival_naming_key(deposit_wallet_id uuid, chain_asset_id uuid) RETURNS bigint
    LANGUAGE sql IMMUTABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT hashtextextended('fiatless:unrequested_arrival_naming:' || deposit_wallet_id::text || ':'
                            || chain_asset_id::text, 0)
$$;

ALTER FUNCTION public.unrequested_arrival_naming_key(uuid, uuid) OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.unrequested_arrival_naming_key(uuid, uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.unrequested_arrival_naming_key(uuid, uuid) TO fiatless_runtime;

-- An effect written without a wallet names one if its asset is requested at its address when it is inserted, after any
-- decision requesting it there commits: the writer resolved it earlier, so an accept beside it would leave it unnamed.
CREATE FUNCTION public.name_requested_effect_at_insert() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    folded boolean;
    holder record;
BEGIN
    SELECT runtime.namespace = 'eip155' INTO folded
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = NEW.blockchain_id;
    -- As the writer's resolveWallet matches: one wallet per address on a network (uq_wallet_meta_blockchain).
    SELECT deposit.id, deposit.wallet_id INTO holder
      FROM public.wallets AS wallet
      JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
      JOIN public.deposit_wallets AS deposit
        ON deposit.wallet_id = wallet.id AND deposit.blockchain_id = meta.blockchain_id
     WHERE NOT COALESCE(folded, false) AND meta.blockchain_id = NEW.blockchain_id
       AND deposit.status = 'active' AND wallet.address = NEW.address AND deposit.address = NEW.address
    UNION ALL
    SELECT deposit.id, deposit.wallet_id
      FROM public.wallets AS wallet
      JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
      JOIN public.deposit_wallets AS deposit
        ON deposit.wallet_id = wallet.id AND deposit.blockchain_id = meta.blockchain_id
     WHERE COALESCE(folded, false) AND meta.blockchain_id = NEW.blockchain_id AND deposit.status = 'active'
       AND lower(btrim(wallet.address)) = NEW.address AND lower(btrim(deposit.address)) = NEW.address;
    IF NOT FOUND THEN
        RETURN NEW;
    END IF;
    PERFORM pg_advisory_xact_lock_shared(public.unrequested_arrival_naming_key(holder.id, NEW.chain_asset_id));
    IF EXISTS (SELECT 1 FROM public.deposit_wallet_requested_assets AS requested
                WHERE requested.deposit_wallet_id = holder.id AND requested.blockchain_id = NEW.blockchain_id
                  AND requested.chain_asset_id = NEW.chain_asset_id) THEN
        NEW.wallet_id := holder.wallet_id;
        -- As the writer does for an owned effect: without it the credit is never posted.
        INSERT INTO public.project_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
        SELECT event.chain_transaction_id, event.blockchain_id, 'deposit'
          FROM public.chain_events AS event
         WHERE event.id = NEW.event_id AND event.chain_transaction_id IS NOT NULL
        ON CONFLICT (chain_transaction_id, role) DO NOTHING;
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.name_requested_effect_at_insert() OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.name_requested_effect_at_insert() FROM PUBLIC;

CREATE TRIGGER chain_effects_name_requested_wallet BEFORE INSERT ON public.chain_effects
    FOR EACH ROW WHEN (NEW.wallet_id IS NULL) EXECUTE FUNCTION public.name_requested_effect_at_insert();

-- What an operator reviewed: a digest of exactly the undecided payments, which a decision must still find.
CREATE FUNCTION public.unrequested_arrival_review(chain_effect_ids uuid[]) RETURNS text
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT left(encode(sha256(convert_to(COALESCE(string_agg(id::text, ',' ORDER BY id), ''), 'UTF8')), 'hex'), 16)
      FROM unnest(chain_effect_ids) AS id
$$;

ALTER FUNCTION public.unrequested_arrival_review(uuid[]) OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.unrequested_arrival_review(uuid[]) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.unrequested_arrival_review(uuid[]) TO fiatless_runtime;

-- The review of a wallet's undecided payments of an asset, as the incident query prints it.
CREATE FUNCTION public.unrequested_arrival_review(deposit_wallet_id uuid, chain_asset_id uuid) RETURNS text
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog'
    AS $$
    SELECT public.unrequested_arrival_review(ARRAY(
        SELECT arrival.chain_effect_id
          FROM public.unrequested_arrivals AS arrival
         WHERE arrival.deposit_wallet_id = unrequested_arrival_review.deposit_wallet_id
           AND arrival.chain_asset_id = unrequested_arrival_review.chain_asset_id
           AND NOT EXISTS (SELECT 1 FROM public.unrequested_arrival_dismissals AS dismissal
                            WHERE dismissal.chain_effect_id = arrival.chain_effect_id)))
$$;

ALTER FUNCTION public.unrequested_arrival_review(uuid, uuid) OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.unrequested_arrival_review(uuid, uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.unrequested_arrival_review(uuid, uuid) TO fiatless_runtime;

COMMIT;
