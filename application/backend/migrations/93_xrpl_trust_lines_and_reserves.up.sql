-- Migration 93 — observed XRPL trust lines and account reserves.
--
-- # Why an account cannot simply receive an issued currency
--
-- On every other chain here, sending a token to an address that has never seen
-- it works: the token contract creates the balance entry, and on Solana the
-- sender can create the associated token account in the same transaction. XRPL
-- is the opposite. An account holds an issued currency only if IT has already
-- created a trust line to that issuer, and only the account itself can create
-- one. A payment to an account with no line does not create one — it fails,
-- burns its fee, and delivers nothing.
--
-- Creating a line is not free either. Every ledger object an account owns raises
-- that account's RESERVE: XRP it holds but can never spend while the object
-- exists. So a trust line is a standing cost, and an account that cannot meet
-- the raised reserve cannot create one at all — the TrustSet fails with
-- tecINSUFFICIENT_RESERVE.
--
-- # Who creates the line, and when
--
-- In v1: THE OPERATOR, out of band, before the address is used for that asset,
-- and this deployment refuses to spend or advertise an issued currency on an
-- account whose line it has not OBSERVED. That is a deliberate, narrow choice
-- and it is written down here rather than in a comment somewhere in Go:
--
--   * Deposits need no help from us. The chain already enforces the line, so a
--     payment to an account without one fails at the sender's expense and no
--     money is lost or half-credited. The failure is visible on chain and the
--     deposit never appears — which is the correct outcome, not a silent one.
--   * Withdrawals DO need help, because they spend. A signed payment to a
--     destination with no line, a frozen line, or an unauthorized line is a fee
--     burned for nothing, and worse, a lane that retries it burns the fee again
--     every cycle. Migration 94 refuses those before anything is signed, and
--     this table is the evidence it refuses against.
--   * Automatic provisioning — funding a fresh deposit account with the reserve
--     and signing its TrustSet — is a sending lane of its own and is NOT in this
--     migration. Until it exists, an unprovisioned account is refused BY NAME
--     rather than attempted and failed.
--
-- What this table is not: a cache the runtime may fall back on when it is
-- absent. There is no fallback. A missing row means "not provisioned", and every
-- consumer treats it as a refusal.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 93 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- ── Account reserves ───────────────────────────────────────────────────────

CREATE TABLE public.xrpl_account_reserves (
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,
    -- Case significant base58. Never folded.
    account_address TEXT NOT NULL CHECK (
        account_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'
    ),

    -- Drops. The ceiling is the protocol's fixed total supply.
    xrp_balance_drops BIGINT NOT NULL CHECK (
        xrp_balance_drops >= 0 AND xrp_balance_drops <= 100000000000000000
    ),
    -- How many reserve-bearing objects the account already owns. A trust line is
    -- one of them, which is why creating one raises the reserve.
    owner_count INTEGER NOT NULL CHECK (owner_count >= 0),

    -- The network's reserve parameters AS OBSERVED, not as remembered. They are
    -- amendable: mainnet's base reserve has been lowered twice, and a hardcoded
    -- value would either strand XRP the account may now spend or -- much worse
    -- -- let the lane spend into the reserve and leave the account unable to pay
    -- for the objects it owns.
    reserve_base_drops BIGINT NOT NULL CHECK (reserve_base_drops > 0),
    reserve_increment_drops BIGINT NOT NULL CHECK (reserve_increment_drops > 0),

    observed_ledger BIGINT NOT NULL CHECK (
        observed_ledger > 0 AND observed_ledger <= 4294967295
    ),
    observed_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT pk_xrpl_account_reserves PRIMARY KEY (blockchain_id, account_address)
);

COMMENT ON TABLE public.xrpl_account_reserves IS
    'Last observed XRP balance, owner count and network reserve parameters per XRPL account.';

-- An observation may only move FORWARD. Overwriting a ledger 900 reading with a
-- ledger 400 one -- two replicas answering from differently-lagged nodes -- would
-- silently reinstate a balance the account no longer has, and every reserve
-- decision after it would be made against the past.
CREATE FUNCTION public.protect_xrpl_account_reserve()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'XRPL account reserve observations are not deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.observed_ledger < OLD.observed_ledger THEN
        RAISE EXCEPTION
            'XRPL account % reserve observation moves backwards from ledger % to %',
            OLD.account_address, OLD.observed_ledger, NEW.observed_ledger
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER xrpl_account_reserves_move_forward
BEFORE UPDATE OR DELETE ON public.xrpl_account_reserves
FOR EACH ROW
EXECUTE FUNCTION public.protect_xrpl_account_reserve();

-- Spendable XRP: what the account holds MINUS what its existing objects lock up.
--
-- NULL when the account has never been observed, and NULL is not zero: a caller
-- comparing NULL to a fee gets NULL, which is not true, so an unobserved account
-- fails closed at every call site without each of them having to remember to
-- check. That is the whole reason this returns NULL rather than 0.
CREATE FUNCTION public.xrpl_account_spendable_drops(
    checked_blockchain_id UUID,
    checked_address TEXT
)
RETURNS BIGINT
LANGUAGE sql
STABLE
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
    SELECT GREATEST(
               0,
               reserve.xrp_balance_drops
                 - reserve.reserve_base_drops
                 - reserve.owner_count::bigint * reserve.reserve_increment_drops
           )
      FROM public.xrpl_account_reserves AS reserve
     WHERE reserve.blockchain_id = checked_blockchain_id
       AND reserve.account_address = checked_address;
$$;

-- Whether the account could afford ONE MORE reserve-bearing object -- which is
-- what creating a trust line costs it. False for an account nobody has observed.
CREATE FUNCTION public.xrpl_account_can_fund_trust_line(
    checked_blockchain_id UUID,
    checked_address TEXT
)
RETURNS boolean
LANGUAGE sql
STABLE
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
    SELECT COALESCE(
               (SELECT reserve.xrp_balance_drops >=
                       reserve.reserve_base_drops
                         + (reserve.owner_count + 1)::bigint * reserve.reserve_increment_drops
                  FROM public.xrpl_account_reserves AS reserve
                 WHERE reserve.blockchain_id = checked_blockchain_id
                   AND reserve.account_address = checked_address),
               false);
$$;

-- ── Trust lines ────────────────────────────────────────────────────────────

CREATE TABLE public.xrpl_trust_lines (
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,
    -- The HOLDER. Not the issuer: the issuer is on the asset.
    account_address TEXT NOT NULL CHECK (
        account_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'
    ),
    chain_asset_id UUID NOT NULL,

    -- Both exact decimals, never a fixed scale: an issued balance carries up to
    -- 16 significant digits with an exponent, and NUMERIC without a typmod is
    -- the only column type that holds one without rounding it.
    -- The limit is how much of the issuer's paper this account is willing to
    -- hold. A balance may not exceed it, so the HEADROOM (limit - balance) is
    -- what decides whether an incoming payment fits.
    trust_limit NUMERIC NOT NULL CHECK (
        trust_limit >= 0 AND trust_limit::text NOT IN ('NaN', 'Infinity', '-Infinity')
    ),
    balance NUMERIC NOT NULL CHECK (
        balance::text NOT IN ('NaN', 'Infinity', '-Infinity')
    ),

    -- WE froze the line. A frozen line cannot send its currency.
    frozen BOOLEAN NOT NULL,
    -- The ISSUER froze it, individually or globally. A peer-frozen line can
    -- neither send nor receive, and nothing this deployment does can unfreeze it.
    peer_frozen BOOLEAN NOT NULL,
    -- The issuer has AUTHORIZED this account to hold its currency. Only
    -- meaningful when the issuer sets RequireAuth (see
    -- xrpl_supported_issuers.requires_authorization); on an issuer that does not,
    -- an unauthorized line is perfectly normal.
    authorized BOOLEAN NOT NULL,

    observed_ledger BIGINT NOT NULL CHECK (
        observed_ledger > 0 AND observed_ledger <= 4294967295
    ),
    observed_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT pk_xrpl_trust_lines
        PRIMARY KEY (blockchain_id, account_address, chain_asset_id),
    CONSTRAINT fk_xrpl_trust_lines_asset
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets(id, blockchain_id)
        ON DELETE RESTRICT
    -- Deliberately NO "balance <= trust_limit" constraint. It reads like an
    -- invariant and is not one: XRPL lets an account lower its limit BELOW what
    -- it already holds -- that is how a holder stops accepting more of an
    -- issuer's paper without giving up what they have. Refusing to record that
    -- state would make the observer error out on a perfectly ordinary line, and
    -- the withdrawal it was observing for would be released and retried forever.
    -- The refusal predicate below already reads the negative headroom as
    -- 'no room' for receiving while still allowing a send, which is exactly what
    -- the ledger allows.
);

CREATE INDEX idx_xrpl_trust_lines_asset
    ON public.xrpl_trust_lines (chain_asset_id, account_address);

COMMENT ON TABLE public.xrpl_trust_lines IS
    'Last observed XRPL trust line per (holder account, issued asset). A missing row means not provisioned, never "unknown, assume fine".';

CREATE FUNCTION public.protect_xrpl_trust_line()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    asset_standard TEXT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        -- A deleted line reads exactly like one that was never provisioned, and
        -- the two are different facts. A closed line is recorded by observing it
        -- with a zero limit, not by removing the row.
        RAISE EXCEPTION 'XRPL trust line observations are not deleted'
            USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'UPDATE' THEN
        IF NEW.observed_ledger < OLD.observed_ledger THEN
            RAISE EXCEPTION
                'XRPL trust line for % observation moves backwards from ledger % to %',
                OLD.account_address, OLD.observed_ledger, NEW.observed_ledger
                USING ERRCODE = '55000';
        END IF;
        IF NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
           NEW.account_address IS DISTINCT FROM OLD.account_address OR
           NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id THEN
            RAISE EXCEPTION 'XRPL trust line identity is immutable'
                USING ERRCODE = '55000';
        END IF;
        RETURN NEW;
    END IF;

    SELECT asset.standard INTO asset_standard
      FROM public.chain_assets AS asset
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL trust line asset does not belong to this network'
            USING ERRCODE = '23503';
    END IF;
    IF asset_standard <> 'xrpl_issued' THEN
        -- XRP needs no trust line. A row here for the native asset would make
        -- every issued-currency guard below answerable for an asset it does not
        -- govern.
        RAISE EXCEPTION 'only an xrpl_issued asset has a trust line, got %', asset_standard
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER xrpl_trust_lines_protected
BEFORE INSERT OR UPDATE OR DELETE ON public.xrpl_trust_lines
FOR EACH ROW
EXECUTE FUNCTION public.protect_xrpl_trust_line();

-- ── The one refusal predicate ──────────────────────────────────────────────
--
-- Returns NULL when the line is usable for `needed` of the asset in the given
-- direction, or the REASON CODE it is not. A reason rather than a boolean
-- because "refused" is four different operator problems -- provision a line,
-- unfreeze it, get authorized, raise the limit -- and collapsing them into one
-- false is how a lane ends up telling somebody nothing.
--
-- direction is 'send' (the account is paying out, so its BALANCE must cover the
-- amount) or 'receive' (the account is being paid, so its HEADROOM must).
CREATE FUNCTION public.xrpl_trust_line_refusal(
    checked_blockchain_id UUID,
    checked_address TEXT,
    checked_chain_asset_id UUID,
    needed NUMERIC,
    direction TEXT
)
RETURNS TEXT
LANGUAGE plpgsql
STABLE
SECURITY INVOKER
SET search_path = pg_catalog, public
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

-- ── Role grants ────────────────────────────────────────────────────────────

-- The runtime observes both tables (it reads the node) and refuses against them.
GRANT SELECT, INSERT, UPDATE ON public.xrpl_account_reserves TO fiatless_runtime;
GRANT SELECT, INSERT, UPDATE ON public.xrpl_trust_lines TO fiatless_runtime;
GRANT EXECUTE ON FUNCTION
    public.xrpl_account_spendable_drops(UUID, TEXT) TO fiatless_runtime;
GRANT EXECUTE ON FUNCTION
    public.xrpl_account_can_fund_trust_line(UUID, TEXT) TO fiatless_runtime;
GRANT EXECUTE ON FUNCTION
    public.xrpl_trust_line_refusal(UUID, TEXT, UUID, NUMERIC, TEXT) TO fiatless_runtime;

-- NO fiatless_admin grants. AdminForth surfaces no XRPL trust-line resource.

COMMIT;
