-- Migration 94 — XRPL withdrawals learn issued currencies.
--
-- Migration 44 refused any XRPL withdrawal whose asset was not `native`, and the
-- reason it gave was correct at the time: the canonical runtime decoded XRP and
-- nothing else, so an IOU could have been signed and sent and then never
-- settled, because nothing would have observed it arriving. That half is done —
-- the decoder now reads RippleState deltas and the allowlist binds
-- (currency, issuer) pairs — so this migration replaces the blanket refusal with
-- the specific ones an issued currency actually needs.
--
-- # A Payment's Amount is a different SHAPE, not a different number
--
-- An XRP payment carries `"Amount": "1000000"` — drops, an integer, as a string.
-- An issued payment carries `"Amount": {"currency":"USD","issuer":"r...",
-- "value":"1.5"}`. There is no scale to multiply by: the value is a decimal with
-- up to 16 significant digits and its own exponent. Recording it as an integer
-- count of anything would truncate it, so the intent sidecar gets its own
-- columns and amount_drops becomes optional. Exactly one form per row.
--
-- # The four refusals, and why they are here rather than only in Go
--
-- An issued payment fails ON CHAIN, after burning its fee, if the destination
-- has no trust line, if either side of the line is frozen, if the issuer
-- requires authorization and has not given it, or if the amount does not fit
-- under the destination's limit. A lane that discovers those by submitting will
-- burn a fee per attempt, per cycle, forever — the failure is permanent and the
-- retry is not. And the treasury cannot pay even the fee if its spendable XRP is
-- inside its own reserve.
--
-- Refusing in the Go worker alone would put the rule one caller away from being
-- skipped. This trigger fires on the row that RECORDS a signature, so a
-- signature that should never have been produced cannot be committed no matter
-- which code path produced it.
--
-- What this does NOT check is the source's reserve for a NATIVE withdrawal.
-- Spending XRP down into the account's own reserve is a real defect and it is
-- older than this migration; changing that arm here would alter behaviour this
-- migration is not about. The issued arm checks it because the fee is the ONLY
-- XRP an issued payment spends, and an IOU balance says nothing about whether
-- the account can pay it.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 94 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

ALTER TABLE public.xrpl_transaction_intents
    ALTER COLUMN amount_drops DROP NOT NULL,
    ADD COLUMN issued_currency TEXT,
    ADD COLUMN issued_issuer TEXT,
    ADD COLUMN issued_value NUMERIC;

COMMENT ON COLUMN public.xrpl_transaction_intents.issued_value IS
    'The exact decimal value signed into the Payment Amount object. NUMERIC without a typmod: an issued amount has no fixed scale.';

ALTER TABLE public.xrpl_transaction_intents
    ADD CONSTRAINT ck_xrpl_transaction_intents_one_amount CHECK (
        (amount_drops IS NOT NULL AND issued_currency IS NULL
             AND issued_issuer IS NULL AND issued_value IS NULL)
        OR
        (amount_drops IS NULL AND issued_currency IS NOT NULL
             AND issued_issuer IS NOT NULL AND issued_value IS NOT NULL)
    ),
    -- A three-character code keeps its case: the ASCII bytes ARE the protocol
    -- identity, so 'usd' and 'USD' are different assets and folding either would
    -- merge two issuers' books. A custom code is 160 bits of uppercase hex.
    ADD CONSTRAINT ck_xrpl_transaction_intents_issued_currency CHECK (
        issued_currency IS NULL OR (
            issued_currency <> 'XRP' AND (
                length(issued_currency) = 3 OR issued_currency ~ '^[0-9A-F]{40}$'
            )
        )
    ),
    ADD CONSTRAINT ck_xrpl_transaction_intents_issued_issuer CHECK (
        issued_issuer IS NULL OR issued_issuer ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$'
    ),
    ADD CONSTRAINT ck_xrpl_transaction_intents_issued_value CHECK (
        issued_value IS NULL OR (
            issued_value > 0 AND
            issued_value::text NOT IN ('NaN', 'Infinity', '-Infinity')
        )
    );

-- ── The signing guard ──────────────────────────────────────────────────────
--
-- SUPERSEDES migration 44's definition. Everything up to the asset standard, and
-- the whole single-send rule after it, is reproduced verbatim; only the standard
-- arm is new. Migration 94's rollback restores migration 44's body.
CREATE OR REPLACE FUNCTION public.validate_new_xrpl_transaction_intent()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_project UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    withdrawal_asset UUID;
    withdrawal_amount NUMERIC;
    asset_standard TEXT;
    asset_currency TEXT;
    asset_issuer TEXT;
    source_refusal TEXT;
    destination_refusal TEXT;
    spendable BIGINT;
    conflicting_intent UUID;
    conflicting_sequence BIGINT;
    conflicting_hash TEXT;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.project_id,
           intent.blockchain_id, intent.chain_asset_id
      INTO intent_protocol, intent_withdrawal, intent_project,
           intent_blockchain, intent_asset
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'xrpl' THEN
        RAISE EXCEPTION 'XRPL transaction intent must describe an xrpl protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_project IS DISTINCT FROM NEW.project_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'XRPL transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;

    SELECT withdrawal.chain_asset_id, withdrawal.amount
      INTO withdrawal_asset, withdrawal_amount
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'XRPL transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard,
           asset.identity ->> 'currency',
           asset.identity ->> 'issuer'
      INTO asset_standard, asset_currency, asset_issuer
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'XRPL transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;

    IF asset_standard = 'native' THEN
        IF NEW.amount_drops IS NULL THEN
            RAISE EXCEPTION 'a native XRPL intent must carry a drops amount'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'xrpl_issued' THEN
        IF NEW.issued_value IS NULL THEN
            RAISE EXCEPTION 'an XRPL issued-currency intent must carry an issued amount'
                USING ERRCODE = '23514';
        END IF;
        -- The signed Amount object must name the asset the withdrawal is FOR.
        -- Two issuers' 'USD' are different money; a signature naming the wrong
        -- one would pay the customer in an asset nobody owes them, out of a
        -- balance this deployment never held.
        IF NEW.issued_currency IS DISTINCT FROM asset_currency OR
           NEW.issued_issuer IS DISTINCT FROM asset_issuer THEN
            RAISE EXCEPTION
                'XRPL issued intent signs %/% but the withdrawal is for %/%',
                NEW.issued_currency, NEW.issued_issuer, asset_currency, asset_issuer
                USING ERRCODE = '23514';
        END IF;
        IF NEW.issued_value IS DISTINCT FROM withdrawal_amount THEN
            RAISE EXCEPTION
                'XRPL issued intent signs % but the withdrawal is for %',
                NEW.issued_value, withdrawal_amount
                USING ERRCODE = '23514';
        END IF;

        -- Each refusal by name. An operator who has to provision a trust line
        -- has a different job from one who has to get authorized or raise a
        -- limit, and a single 'cannot pay' would tell them none of it.
        source_refusal := public.xrpl_trust_line_refusal(
            NEW.blockchain_id, NEW.source_address, withdrawal_asset,
            NEW.issued_value, 'send');
        IF source_refusal IS NOT NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % %',
                NEW.source_address, source_refusal
                USING ERRCODE = '55000';
        END IF;
        destination_refusal := public.xrpl_trust_line_refusal(
            NEW.blockchain_id, NEW.destination_address, withdrawal_asset,
            NEW.issued_value, 'receive');
        IF destination_refusal IS NOT NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: destination % %',
                NEW.destination_address, destination_refusal
                USING ERRCODE = '55000';
        END IF;

        -- The fee is XRP even when the payment is not, and it must come from
        -- OUTSIDE the account's reserve. An account whose whole balance is
        -- reserve holds a full IOU balance it cannot move at all.
        spendable := public.xrpl_account_spendable_drops(
            NEW.blockchain_id, NEW.source_address);
        IF spendable IS NULL THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % has no observed XRP reserve state',
                NEW.source_address
                USING ERRCODE = '55000';
        END IF;
        IF spendable < NEW.fee_drops THEN
            RAISE EXCEPTION
                'XRPL issued withdrawal refused before signing: source % has % spendable drops and the fee is %',
                NEW.source_address, spendable, NEW.fee_drops
                USING ERRCODE = '55000';
        END IF;
    ELSE
        RAISE EXCEPTION 'XRPL withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- THE SINGLE-SEND RULE. Unchanged from migration 44; see that file for why
    -- both halves of the proof are required.
    SELECT previous.signed_transaction_intent_id, previous.account_sequence
      INTO conflicting_intent, conflicting_sequence
      FROM public.xrpl_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.account_sequence IS DISTINCT FROM NEW.account_sequence
     LIMIT 1;
    IF FOUND AND NOT public.xrpl_signed_send_is_provably_absent(
            NEW.withdrawal_id, NEW.blockchain_id) THEN
        SELECT landed.tx_hash INTO conflicting_hash
          FROM public.signed_transaction_intents AS signed
          JOIN public.chain_transactions AS landed
            ON landed.blockchain_id = signed.blockchain_id
           AND landed.tx_hash = signed.tx_hash
         WHERE signed.withdrawal_id = NEW.withdrawal_id
           AND signed.blockchain_id = NEW.blockchain_id
           AND signed.protocol = 'xrpl'
         LIMIT 1;
        IF conflicting_hash IS NOT NULL THEN
            RAISE EXCEPTION
                'withdrawal % already has signed intent % at sequence % whose transaction % is on chain; that signing consumed its sequence and paying again would pay twice',
                NEW.withdrawal_id, conflicting_intent, conflicting_sequence,
                conflicting_hash
                USING ERRCODE = '55000';
        END IF;
        RAISE EXCEPTION
            'withdrawal % already has signed intent % at sequence % whose ledger window is still open as far as this deployment has ingested; reuse that sequence, or wait until the canonical lane has read past its LastLedgerSequence',
            NEW.withdrawal_id, conflicting_intent, conflicting_sequence
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$$;

COMMIT;
