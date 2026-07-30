BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 9 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 9 — the first repair above the frozen v1 baseline.
--
-- THE DEFECT
--
-- A history job carries frozen_upper_boundary (H) and no lower bound at all. The
-- walk therefore runs backwards from H until the PROVIDER says "no more", and on
-- every newest-first pager that answer is ambiguous: an address with no older
-- history and an index that was pruned or never built below some point return the
-- same short page, byte for byte.
--
-- Solana states it plainly already — getSignaturesForAddress reads a per-address
-- index with its own lifetime, and no Solana RPC can be asked how far back that
-- index goes. So "done" is believed rather than proven, the wallet is marked
-- 'completed', and nothing ever re-runs a completed wallet. Deposits below the
-- index's real floor are missed permanently, not late.
--
-- WHAT A FLOOR IS WORTH
--
-- The ambiguity only exists when the walk has to reach an unknown point. A wallet
-- this deployment ALLOCATED has a knowable one: it was activated at a position
-- this process observed, and nothing can predate the address's own creation. The
-- range below that needs no evidence because it cannot contain anything.
--
-- A wallet enrolled because its address ALREADY existed has no such point. That
-- is the case that must not be certified without a provider contract stating its
-- address index reaches the floor — which is what the adapters refuse to invent.
--
-- NULL IS THE UNTRUSTED CASE, and it is the default on purpose: a row that
-- predates this column, or an enqueue path that forgets to set it, gets the
-- answer that refuses rather than the one that certifies.
ALTER TABLE public.deposit_wallets
    ADD COLUMN history_floor_position bigint;

-- A position is a chain position: never negative. Stated as a CHECK rather than
-- trusted from the writer because a negative floor would silently widen the range
-- a walk claims to have covered, which is the direction that loses money.
ALTER TABLE public.deposit_wallets
    ADD CONSTRAINT ck_deposit_wallets_history_floor_position
    CHECK (history_floor_position IS NULL OR history_floor_position >= 0);

COMMENT ON COLUMN public.deposit_wallets.history_floor_position IS
    'The oldest chain position this wallet''s history must cover, or NULL when no '
    'trustworthy floor exists. Set from the observed checkpoint when THIS deployment '
    'allocated the address, because nothing can predate the address''s own creation. '
    'Left NULL for a wallet enrolled from an address that already existed: a '
    'newest-first pager cannot distinguish "no older history" from "index does not '
    'reach that far", so certifying such a walk requires a provider retention '
    'contract rather than the provider''s own short page.';

COMMIT;
