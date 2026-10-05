BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback: the refusal as version 8 left it. The lock and the evidence guard are version 33's, unchanged: the
-- head's down is the first statement of any rollback.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items,
           public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_native_plans,
           public.evm_sweep_erc20_plans,
           public.evm_sweep_erc20_plan_legs,
           public.evm_sweep_balance_observations,
           public.evm_sweep_erc20_balance_observations,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_transaction_links,
           public.evm_sweep_fee_settlements
    IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.market_rate_provider_polls, public.market_rate_observations,
           public.market_rate_source_states
    IN ACCESS EXCLUSIVE MODE;

DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

CREATE OR REPLACE FUNCTION public.xrpl_trust_line_refusal(checked_blockchain_id uuid, checked_address text, checked_chain_asset_id uuid, needed numeric, direction text) RETURNS text
    LANGUAGE plpgsql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    line public.xrpl_trust_lines%ROWTYPE;
    -- NOT named issuer_address. plpgsql resolves an unqualified name to the
    -- VARIABLE before the column, so `policy.issuer_address = issuer_address`
    -- with a variable of that name is ambiguous and the function raises 42702
    -- at runtime -- on every call, having compiled and installed cleanly.
    asset_issuer TEXT;
    issuer_requires_auth BOOLEAN;
BEGIN
    IF direction NOT IN ('send', 'receive') THEN
        RAISE EXCEPTION 'unknown XRPL trust line direction %', direction
            USING ERRCODE = '23514';
    END IF;
    IF needed IS NULL OR needed <= 0 THEN
        RAISE EXCEPTION 'an XRPL trust line check needs a positive amount'
            USING ERRCODE = '23514';
    END IF;

    SELECT asset.identity ->> 'issuer' INTO asset_issuer
      FROM public.chain_assets AS asset
     WHERE asset.id = checked_chain_asset_id
       AND asset.blockchain_id = checked_blockchain_id
       AND asset.standard = 'xrpl_issued';
    IF NOT FOUND THEN
        RETURN 'asset_is_not_an_xrpl_issued_currency';
    END IF;

    SELECT policy.requires_authorization INTO issuer_requires_auth
      FROM public.xrpl_supported_issuers AS policy
     WHERE policy.blockchain_id = checked_blockchain_id
       AND policy.issuer_address = asset_issuer;
    IF NOT FOUND THEN
        -- The approval was withdrawn, or this row predates the policy. Either
        -- way the operator has not said they will hold this issuer's paper.
        RETURN 'issuer_is_not_approved';
    END IF;

    -- The issuer itself never needs a trust line to its own currency: it has no
    -- balance in the line, it IS the obligation. A payment sourced from the
    -- issuer creates the currency.
    IF checked_address = asset_issuer THEN
        RETURN NULL;
    END IF;

    SELECT * INTO line
      FROM public.xrpl_trust_lines AS trust
     WHERE trust.blockchain_id = checked_blockchain_id
       AND trust.account_address = checked_address
       AND trust.chain_asset_id = checked_chain_asset_id;
    IF NOT FOUND THEN
        RETURN 'trust_line_is_not_provisioned';
    END IF;
    -- A zero limit with a zero balance is how an observer writes down "the node
    -- answered and there is no line here" -- rippled deletes a trust line the
    -- moment both reach zero, so this IS the closed state. It gets the same name
    -- as no row at all, because the operator's fix is the same one: create the
    -- line. Leaving it to fall through would instead report "the limit leaves no
    -- room", which sends them to raise a limit on an object that does not exist.
    IF line.trust_limit = 0 AND line.balance = 0 THEN
        RETURN 'trust_line_is_not_provisioned';
    END IF;
    IF line.peer_frozen THEN
        RETURN 'trust_line_is_frozen_by_the_issuer';
    END IF;
    IF line.frozen THEN
        RETURN 'trust_line_is_frozen_by_this_deployment';
    END IF;
    IF issuer_requires_auth AND NOT line.authorized THEN
        RETURN 'holder_is_not_authorized_by_the_issuer';
    END IF;

    IF direction = 'send' THEN
        IF line.balance < needed THEN
            RETURN 'trust_line_balance_is_insufficient';
        END IF;
    ELSE
        IF line.trust_limit - line.balance < needed THEN
            RETURN 'trust_line_limit_leaves_no_room';
        END IF;
    END IF;
    RETURN NULL;
END;
$$;

ALTER TABLE public.xrpl_trust_lines
    DROP COLUMN issuer_transfer_rate,
    DROP COLUMN issuer_global_freeze;

COMMIT;
