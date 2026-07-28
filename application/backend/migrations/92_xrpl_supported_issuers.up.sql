-- Migration 92 — the operator states which XRPL issuers this deployment holds.
--
-- An XRPL issued currency is not a token contract. It is an IOU: a promise by
-- one named account to redeem what it issued, and its value is entirely that
-- account's credit. "USD" is not an asset — (USD, rvYAfWj5gh67oV6fW32ZzP3Aw4Eubs59B)
-- is one asset and (USD, rQ3fNyLjbvcDaPNS4EAJY8aT9zR3uGk17c) is a different one,
-- issued by a different company, worth whatever that company is worth.
--
-- So an allowlist keyed on the currency code alone is not merely imprecise, it
-- is a way to credit one issuer's holders out of another's payments. Every key
-- in this lane is the PAIR, and this table is the half of it an operator has to
-- state deliberately: which issuers' paper this deployment is willing to hold at
-- all. Anything else is refused at admission, in SQL, so no Go path can admit an
-- asset the operator never approved.
--
-- # Why the enforcement is a trigger on chain_assets and not a check in Go
--
-- chain_assets rows are immutable once written and the allowlist revision that
-- names them can never be edited or deleted. An asset admitted against an issuer
-- nobody approved is therefore permanent. The refusal has to be where the row is
-- born, and that is the INSERT, not the caller.
--
-- # No wildcards
--
-- There is deliberately no "all issuers of USD" row and no pattern column. The
-- primary key is one exact classic address, and the CHECK admits nothing that is
-- not one, so "we accept anyone's USD" cannot be expressed. It is not an
-- oversight: the whole point of the policy is that a human named the issuer.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 92 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

CREATE TABLE public.xrpl_supported_issuers (
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,

    -- XRPL classic addresses are base58 on the ripple alphabet and are CASE
    -- SIGNIFICANT. No lower()/upper() appears anywhere near this column: folding
    -- would produce a string no valid address equals, and every lookup against
    -- it would then match nothing while looking like a policy that was checked.
    issuer_address TEXT NOT NULL CHECK (
        issuer_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'
    ),

    -- Whether this issuer sets the RequireAuth account flag. An issuer that does
    -- will not let an account hold its currency until the issuer has explicitly
    -- authorized that account's trust line, so a payment to an unauthorized
    -- holder fails on chain. It is stated by the operator rather than observed
    -- because it decides whether an UNSET authorization flag on a trust line is
    -- normal or is a refusal — and reading a missing flag as "fine" on a
    -- RequireAuth issuer is a payment that burns its fee and delivers nothing.
    requires_authorization BOOLEAN NOT NULL,

    -- Evidence, not authority: who approved this issuer and why.
    approved_by TEXT NOT NULL CHECK (btrim(approved_by) <> '' AND length(approved_by) <= 255),
    reason TEXT NOT NULL CHECK (btrim(reason) <> '' AND length(reason) <= 1000),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT pk_xrpl_supported_issuers PRIMARY KEY (blockchain_id, issuer_address)
);

COMMENT ON TABLE public.xrpl_supported_issuers IS
    'Operator policy: the exact XRPL accounts whose issued currencies this deployment will hold.';

-- Approving an issuer is a decision, and rewriting the decision after assets
-- have been admitted against it would silently change what those assets mean.
-- Withdrawing one is allowed only while nothing depends on it.
CREATE FUNCTION public.protect_xrpl_supported_issuer()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    dependents BIGINT;
BEGIN
    IF TG_OP = 'UPDATE' THEN
        RAISE EXCEPTION 'an XRPL issuer approval is immutable; withdraw it and approve again'
            USING ERRCODE = '55000';
    END IF;
    SELECT count(*) INTO dependents
      FROM public.chain_assets AS asset
     WHERE asset.blockchain_id = OLD.blockchain_id
       AND asset.standard = 'xrpl_issued'
       AND asset.identity ->> 'issuer' = OLD.issuer_address;
    IF dependents > 0 THEN
        -- chain_assets rows cannot be deleted, so this would leave an admitted,
        -- decodable asset whose issuer the policy no longer names -- a state no
        -- later check could distinguish from one that was never approved.
        RAISE EXCEPTION
            'cannot withdraw XRPL issuer %: % admitted asset(s) name it',
            OLD.issuer_address, dependents
            USING ERRCODE = '55000';
    END IF;
    RETURN OLD;
END;
$$;

CREATE TRIGGER xrpl_supported_issuers_protected
BEFORE UPDATE OR DELETE ON public.xrpl_supported_issuers
FOR EACH ROW
EXECUTE FUNCTION public.protect_xrpl_supported_issuer();

-- ── Admission refuses an unapproved issuer ─────────────────────────────────

CREATE FUNCTION public.validate_xrpl_issued_asset_issuer()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    claimed_currency TEXT;
    claimed_issuer TEXT;
BEGIN
    IF NEW.standard <> 'xrpl_issued' THEN
        RETURN NEW;
    END IF;
    IF NEW.amount_model <> 'xrpl_decimal' OR NEW.decimals IS NOT NULL THEN
        -- An issued currency carried on a fixed scale would truncate every
        -- balance it holds to that scale. It has none: the value is a decimal
        -- with an exponent, and ck_chain_assets_amount_model already pairs the
        -- model with a NULL decimals. Saying it HERE names the asset standard
        -- that got it wrong instead of a constraint three layers down.
        RAISE EXCEPTION
            'XRPL issued asset % must use amount_model xrpl_decimal with no decimals', NEW.asset_key
            USING ERRCODE = '23514';
    END IF;

    claimed_currency := NEW.identity ->> 'currency';
    claimed_issuer := NEW.identity ->> 'issuer';
    IF claimed_currency IS NULL OR claimed_issuer IS NULL THEN
        RAISE EXCEPTION
            'XRPL issued asset % must name both a currency and an issuer', NEW.asset_key
            USING ERRCODE = '23514';
    END IF;
    -- The key IS the pair. Comparing them here is what stops an identity saying
    -- one issuer while the key -- which every runtime binding is derived from --
    -- says another.
    IF NEW.asset_key IS DISTINCT FROM 'xrpl:' || claimed_currency || ':' || claimed_issuer THEN
        RAISE EXCEPTION
            'XRPL issued asset key % does not spell its own (currency, issuer) identity', NEW.asset_key
            USING ERRCODE = '23514';
    END IF;

    IF NOT EXISTS (
        SELECT 1
          FROM public.xrpl_supported_issuers AS policy
         WHERE policy.blockchain_id = NEW.blockchain_id
           AND policy.issuer_address = claimed_issuer
    ) THEN
        RAISE EXCEPTION
            'XRPL issuer % is not approved on this network; approve it before admitting %',
            claimed_issuer, NEW.asset_key
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER chain_assets_xrpl_issuer_is_approved
BEFORE INSERT ON public.chain_assets
FOR EACH ROW
EXECUTE FUNCTION public.validate_xrpl_issued_asset_issuer();

-- ── Role grants ────────────────────────────────────────────────────────────

-- The runtime READS the policy (the outbound preflight asks whether an issuer
-- requires authorization). It does not write it: approving an issuer is an
-- operator act through the ops CLI, which connects as the schema owner.
GRANT SELECT ON public.xrpl_supported_issuers TO fiatless_runtime;

-- NO fiatless_admin grant. AdminForth surfaces no XRPL issuer resource, and
-- TestDatabaseRoleBoundaryMatchesAdminForthResources asserts the admin role
-- reads exactly what AdminForth exposes. Add the grant with the resource.

COMMIT;
