BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 47 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 47 — the Bitcoin consolidation sweep.
--
-- Withdrawals spend the treasury and nothing else. Deposits land on per-wallet
-- addresses. Without this lane the two never meet: every Bitcoin withdrawal
-- fails to fund while the money sits on deposit addresses, and "insufficient
-- funds" is exactly what an empty wallet looks like.
--
-- # Why this is not the EVM sweep with different addresses
--
-- The EVM lane is built on evm_sweep_nonce_allocations: one allocation, one
-- address, one transaction, and a gas top-up leg that must fund the deposit
-- address before it can pay for its own transfer. Every part of that is an
-- account-model artefact.
--
-- A Bitcoin consolidation is ONE transaction spending many outpoints across many
-- addresses, and it needs no top-up at all — the miner takes the difference
-- between the inputs and the outputs, so the swept coins pay their own way. The
-- per-address pipeline has nothing to model here.
--
-- What it does reuse is bitcoin_utxo_reservations (migration 41), which already
-- carries purpose = 'consolidation' and already answers "which coins". The
-- reservation IS the plan.
--
-- # The ledger, and the hole this migration exists to close
--
-- A project's balance is the sum of project_asset_postings, and the confirmation
-- worker posts one for every confirmed effect on an address it can attribute to
-- a project. A consolidation produces effects on both sides:
--
--     deposit_1  -a
--     deposit_2  -b
--     treasury   +(a + b - fee)
--
-- The deposit legs attribute through deposit_wallets and post by themselves. The
-- TREASURY LEG DOES NOT: the treasury is a signer address, never a deposit
-- wallet, so nothing links that effect to the project. Left alone, a sweep
-- debits the project by the full swept amount and credits back nothing — the
-- ledger silently loses the entire principal, once per sweep, and the only
-- symptom is a balance that is too low.
--
-- evm_sweep_transaction_links closes the same hole for EVM, and cannot be reused:
-- it is UNIQUE on chain_transaction_id with a single source_address column, and a
-- consolidation has many sources. Section 3 is the Bitcoin-shaped equivalent.

-- ── 1. The run ─────────────────────────────────────────────────────────────
--
-- One run is one consolidation transaction, from "these coins are committed"
-- through to "the chain confirmed it".

CREATE TABLE public.bitcoin_sweep_runs (
    id UUID PRIMARY KEY,
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,
    chain_asset_id UUID NOT NULL,

    status VARCHAR(16) NOT NULL DEFAULT 'queued',

    -- The coins. NULL only in 'queued', before selection has run; from
    -- 'signing' onwards the run is bound to a fixed set of outpoints and every
    -- retry re-signs over the SAME ones, which is what makes a retry safe on a
    -- chain where nothing expires.
    reservation_id UUID REFERENCES public.bitcoin_utxo_reservations(id) ON DELETE RESTRICT,

    -- Where the coins go. Case significant: bech32 and base58check are not hex
    -- and must never be folded.
    treasury_address TEXT NOT NULL CHECK (btrim(treasury_address) <> ''),

    lease_owner VARCHAR(255),
    lease_acquired_at TIMESTAMPTZ(6),
    lease_expires_at TIMESTAMPTZ(6),
    lease_fencing_token BIGINT NOT NULL DEFAULT 0 CHECK (lease_fencing_token >= 0),
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    max_attempts INTEGER NOT NULL DEFAULT 20 CHECK (max_attempts > 0),
    last_attempt_at TIMESTAMPTZ(6),
    next_attempt_at TIMESTAMPTZ(6),

    failure_code VARCHAR(100),
    created_by VARCHAR(255) NOT NULL CHECK (btrim(created_by) <> ''),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp(),
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp(),

    CONSTRAINT fk_bitcoin_sweep_runs_asset
        FOREIGN KEY (chain_asset_id, blockchain_id)
        REFERENCES public.chain_assets(id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT ck_bitcoin_sweep_runs_status CHECK (
        status IN ('queued', 'signing', 'broadcast', 'confirmed', 'failed')
    ),
    -- A run that has SENT must name its coins. Losing the link would leave an
    -- unattributable hold on customer funds, exactly as it would for a
    -- withdrawal.
    --
    -- `signing` is deliberately permissive in both directions, because selection
    -- happens inside it: a run is claimed into `signing` with no coins, picks
    -- them, and only then signs. Requiring a reservation there would make the
    -- claim itself impossible; forbidding one would undo it a statement later.
    CONSTRAINT ck_bitcoin_sweep_runs_reservation_by_status CHECK (
        (status = 'queued' AND reservation_id IS NULL) OR
        (status = 'signing') OR
        (status IN ('broadcast', 'confirmed') AND reservation_id IS NOT NULL) OR
        (status = 'failed')
    ),
    CONSTRAINT ck_bitcoin_sweep_runs_lease CHECK (
        (
            status = 'signing' AND
            lease_owner IS NOT NULL AND btrim(lease_owner) <> '' AND
            lease_acquired_at IS NOT NULL AND lease_expires_at IS NOT NULL AND
            lease_expires_at > lease_acquired_at AND
            lease_fencing_token > 0 AND attempt_count > 0 AND last_attempt_at IS NOT NULL
        ) OR (
            status <> 'signing' AND
            lease_owner IS NULL AND lease_acquired_at IS NULL AND lease_expires_at IS NULL
        )
    ),
    CONSTRAINT ck_bitcoin_sweep_runs_attempts CHECK (attempt_count <= max_attempts),
    CONSTRAINT ck_bitcoin_sweep_runs_failure CHECK (
        (status = 'failed' AND failure_code IS NOT NULL AND btrim(failure_code) <> '') OR
        (status <> 'failed' AND failure_code IS NULL)
    ),
    CONSTRAINT ck_bitcoin_sweep_runs_updated CHECK (updated_at >= created_at)
);

-- At most one run in flight per network. A consolidation is not urgent and two
-- concurrent runs would race for the same coins; serialising them costs nothing
-- and removes the race entirely.
CREATE UNIQUE INDEX uq_bitcoin_sweep_runs_in_flight
    ON public.bitcoin_sweep_runs (blockchain_id)
    WHERE status IN ('queued', 'signing', 'broadcast');

CREATE UNIQUE INDEX uq_bitcoin_sweep_runs_reservation
    ON public.bitcoin_sweep_runs (reservation_id)
    WHERE reservation_id IS NOT NULL;

CREATE INDEX idx_bitcoin_sweep_runs_claim
    ON public.bitcoin_sweep_runs (blockchain_id, status, next_attempt_at);

-- The reservation a run points at must be a CONSOLIDATION reservation for the
-- same project and network. A withdrawal's reservation reaching this lane would
-- have its coins swept to the treasury while the withdrawal still believed it
-- was funded by them.
CREATE FUNCTION public.validate_bitcoin_sweep_run_reservation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    reservation_purpose TEXT;
    reservation_project UUID;
    reservation_blockchain UUID;
BEGIN
    IF NEW.reservation_id IS NULL THEN
        RETURN NEW;
    END IF;
    SELECT purpose, project_id, blockchain_id
      INTO reservation_purpose, reservation_project, reservation_blockchain
      FROM public.bitcoin_utxo_reservations
     WHERE id = NEW.reservation_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'bitcoin sweep run % names reservation % which does not exist',
            NEW.id, NEW.reservation_id
            USING ERRCODE = '23503';
    END IF;
    IF reservation_purpose IS DISTINCT FROM 'consolidation' THEN
        RAISE EXCEPTION 'bitcoin sweep run % names a % reservation, not a consolidation',
            NEW.id, reservation_purpose
            USING ERRCODE = '23514';
    END IF;
    IF reservation_project IS DISTINCT FROM NEW.project_id OR
       reservation_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'bitcoin sweep run % and its reservation disagree about project or network',
            NEW.id
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER bitcoin_sweep_runs_validate_reservation
BEFORE INSERT OR UPDATE ON public.bitcoin_sweep_runs
FOR EACH ROW
EXECUTE FUNCTION public.validate_bitcoin_sweep_run_reservation();

-- ── 2. The signed parameters ───────────────────────────────────────────────
--
-- Modelled on bitcoin_transaction_intents (migration 42), with one difference
-- that is worth stating rather than inferring: a consolidation HAS NO CHANGE
-- OUTPUT. Everything the inputs carry, minus the fee, goes to the treasury —
-- change would mean leaving coins behind on a deposit address, which is the
-- exact thing this lane exists to stop.

CREATE TABLE public.bitcoin_sweep_intents (
    id UUID PRIMARY KEY,
    run_id UUID NOT NULL REFERENCES public.bitcoin_sweep_runs(id) ON DELETE RESTRICT,
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,

    -- THE BINDING, as in migration 42: the exact outpoints this transaction
    -- spends, held durably before it was signed.
    reservation_id UUID NOT NULL
        REFERENCES public.bitcoin_utxo_reservations(id) ON DELETE RESTRICT,

    -- 0x-prefixed and lowercase, like every hash in this deployment. A node
    -- answers in bare hex; admitting that spelling too would let one
    -- transaction exist under two identities.
    txid TEXT NOT NULL CHECK (txid ~ '^0x[0-9a-f]{64}$'),

    input_count INTEGER NOT NULL CHECK (input_count > 0),
    input_total_sat BIGINT NOT NULL,
    treasury_sat BIGINT NOT NULL,
    fee_sat BIGINT NOT NULL,
    treasury_script BYTEA NOT NULL CHECK (octet_length(treasury_script) > 0),

    fee_rate_sat_per_vbyte BIGINT NOT NULL CHECK (
        fee_rate_sat_per_vbyte > 0 AND fee_rate_sat_per_vbyte <= 100000
    ),
    estimated_vsize INTEGER NOT NULL CHECK (
        estimated_vsize > 0 AND estimated_vsize <= 100000
    ),
    lock_time BIGINT NOT NULL DEFAULT 0 CHECK (lock_time >= 0 AND lock_time <= 4294967295),

    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp(),

    -- THE VALUE IDENTITY. On a UTXO chain the fee is not a field — it is what is
    -- left over, and a miner takes exactly that. Two outputs' worth of arithmetic
    -- with no third term, because there is no change.
    CONSTRAINT ck_bitcoin_sweep_intents_balance CHECK (
        input_total_sat = treasury_sat + fee_sat
    ),
    CONSTRAINT ck_bitcoin_sweep_intents_amounts CHECK (
        treasury_sat > 0 AND fee_sat > 0 AND
        input_total_sat > 0 AND input_total_sat <= 2100000000000000
    ),
    -- At least the relay floor of 1 sat/vB. Below it a transaction is not slow,
    -- it is refused by every node it is offered to, and the send reports success.
    CONSTRAINT ck_bitcoin_sweep_intents_relay_floor CHECK (
        fee_sat >= estimated_vsize
    ),
    -- A sweep that pays more in fees than it moves is worse than not sweeping.
    -- Stated as a hard bound rather than a policy knob because no configuration
    -- should be able to authorise it.
    CONSTRAINT ck_bitcoin_sweep_intents_fee_below_principal CHECK (
        fee_sat < treasury_sat
    ),
    CONSTRAINT uq_bitcoin_sweep_intents_run_txid UNIQUE (run_id, txid)
);

CREATE INDEX idx_bitcoin_sweep_intents_run
    ON public.bitcoin_sweep_intents (run_id, created_at DESC);
CREATE INDEX idx_bitcoin_sweep_intents_reservation
    ON public.bitcoin_sweep_intents (reservation_id);

CREATE FUNCTION public.reject_bitcoin_sweep_intent_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    RAISE EXCEPTION 'Bitcoin sweep intents are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER bitcoin_sweep_intents_immutable
BEFORE UPDATE OR DELETE ON public.bitcoin_sweep_intents
FOR EACH ROW
EXECUTE FUNCTION public.reject_bitcoin_sweep_intent_mutation();

-- An intent may only describe the coins its run reserved.
CREATE FUNCTION public.validate_new_bitcoin_sweep_intent()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    run_reservation UUID;
    run_project UUID;
    run_blockchain UUID;
    reserved_sat BIGINT;
    reserved_inputs INTEGER;
    reservation_status TEXT;
BEGIN
    SELECT reservation_id, project_id, blockchain_id
      INTO run_reservation, run_project, run_blockchain
      FROM public.bitcoin_sweep_runs
     WHERE id = NEW.run_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'bitcoin sweep intent names run % which does not exist', NEW.run_id
            USING ERRCODE = '23503';
    END IF;
    IF run_reservation IS DISTINCT FROM NEW.reservation_id THEN
        RAISE EXCEPTION 'bitcoin sweep intent reserves % but its run holds %',
            NEW.reservation_id, run_reservation
            USING ERRCODE = '23514';
    END IF;
    IF run_project IS DISTINCT FROM NEW.project_id OR
       run_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'bitcoin sweep intent and its run disagree about project or network'
            USING ERRCODE = '23514';
    END IF;

    SELECT reserved_amount_sat, input_count, status
      INTO reserved_sat, reserved_inputs, reservation_status
      FROM public.bitcoin_utxo_reservations
     WHERE id = NEW.reservation_id;
    IF reservation_status IS DISTINCT FROM 'active' THEN
        RAISE EXCEPTION 'bitcoin sweep intent signs over a % reservation', reservation_status
            USING ERRCODE = '23514';
    END IF;
    -- The transaction must spend the reservation ENTIRELY. A consolidation that
    -- quietly left some reserved coins unspent would hold them out of the
    -- selectable set forever while claiming to have swept them.
    IF NEW.input_total_sat IS DISTINCT FROM reserved_sat OR
       NEW.input_count IS DISTINCT FROM reserved_inputs THEN
        RAISE EXCEPTION
            'bitcoin sweep intent spends % sat over % inputs but reservation % holds % sat over % inputs',
            NEW.input_total_sat, NEW.input_count, NEW.reservation_id,
            reserved_sat, reserved_inputs
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER bitcoin_sweep_intents_validate
BEFORE INSERT ON public.bitcoin_sweep_intents
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_bitcoin_sweep_intent();

-- ── 3. The ownership link ──────────────────────────────────────────────────
--
-- This is the table the confirmation worker joins to attribute the TREASURY
-- effect of a consolidation to its project. Section 0 explains what its absence
-- costs; the shape here differs from evm_sweep_transaction_links in the one way
-- that matters, which is that a consolidation has MANY source addresses and so
-- gets many rows per transaction.

CREATE TABLE public.bitcoin_sweep_transaction_links (
    id UUID PRIMARY KEY,
    run_id UUID NOT NULL REFERENCES public.bitcoin_sweep_runs(id) ON DELETE RESTRICT,
    sweep_intent_id UUID NOT NULL
        REFERENCES public.bitcoin_sweep_intents(id) ON DELETE RESTRICT,
    chain_transaction_id UUID NOT NULL,
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,
    tx_hash TEXT NOT NULL CHECK (tx_hash ~ '^0x[0-9a-f]{64}$'),

    -- One address this transaction is known to control. Case significant, and
    -- deliberately not constrained to a shape: Bitcoin addresses are bech32,
    -- bech32m or base58check depending on the output type, and a regex tight
    -- enough to be meaningful would reject a future one.
    address TEXT NOT NULL CHECK (btrim(address) <> ''),
    -- Whether this row names where coins went rather than where they came from.
    -- The treasury row is the one that closes the ledger hole; the source rows
    -- are recorded so the link set describes the whole transaction.
    is_treasury BOOLEAN NOT NULL,

    linked_by VARCHAR(255) NOT NULL CHECK (btrim(linked_by) <> ''),
    linked_at TIMESTAMPTZ(6) NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT clock_timestamp(),

    CONSTRAINT fk_bitcoin_sweep_transaction_links_transaction
        FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions(id, blockchain_id) ON DELETE RESTRICT,
    CONSTRAINT uq_bitcoin_sweep_transaction_links_address
        UNIQUE (chain_transaction_id, blockchain_id, address)
);

CREATE INDEX idx_bitcoin_sweep_transaction_links_transaction
    ON public.bitcoin_sweep_transaction_links (chain_transaction_id, blockchain_id);
CREATE INDEX idx_bitcoin_sweep_transaction_links_run
    ON public.bitcoin_sweep_transaction_links (run_id);

-- Exactly one treasury row per transaction. Two would mean two destinations
-- claiming the same credit; none means the credit is dropped, which is the
-- failure this whole section exists to prevent.
CREATE UNIQUE INDEX uq_bitcoin_sweep_transaction_links_treasury
    ON public.bitcoin_sweep_transaction_links (chain_transaction_id, blockchain_id)
    WHERE is_treasury;

-- A link is evidence about a transaction that has already happened. Editing one
-- would re-attribute money after the fact.
CREATE FUNCTION public.reject_bitcoin_sweep_link_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    RAISE EXCEPTION 'Bitcoin sweep transaction links are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER bitcoin_sweep_transaction_links_immutable
BEFORE UPDATE OR DELETE ON public.bitcoin_sweep_transaction_links
FOR EACH ROW
EXECUTE FUNCTION public.reject_bitcoin_sweep_link_mutation();

-- ── 4. Signed coins cannot be handed back ──────────────────────────────────
--
-- Migration 42 closed this for withdrawals. The reasoning is identical and the
-- hazard is worse here, because a sweep's coins are the ones a withdrawal would
-- select next: release a signed consolidation's reservation, let a withdrawal
-- take those coins and broadcast, and the still-valid consolidation bytes can
-- confirm first — invalidating the withdrawal, which reports broadcast and never
-- confirms.
--
-- The function is REPLACED rather than supplemented because one trigger already
-- owns this decision. Both tables are checked here; a second trigger would make
-- the guard's completeness depend on trigger ordering.
CREATE OR REPLACE FUNCTION public.reject_release_of_signed_bitcoin_reservation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    signed_intent UUID;
BEGIN
    IF NEW.status <> 'released' OR OLD.status = 'released' THEN
        RETURN NEW;
    END IF;
    SELECT intent.signed_transaction_intent_id INTO signed_intent
      FROM public.bitcoin_transaction_intents AS intent
     WHERE intent.reservation_id = NEW.id
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'bitcoin reservation % was signed by intent % and cannot be released; a signed Bitcoin transaction never expires, so the coins must be observed spent and the reservation consumed instead',
            NEW.id, signed_intent
            USING ERRCODE = '55000';
    END IF;
    SELECT sweep_intent.id INTO signed_intent
      FROM public.bitcoin_sweep_intents AS sweep_intent
     WHERE sweep_intent.reservation_id = NEW.id
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'bitcoin reservation % was signed by sweep intent % and cannot be released; a signed Bitcoin transaction never expires, so the coins must be observed spent and the reservation consumed instead',
            NEW.id, signed_intent
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

-- ── 5. Role grants ─────────────────────────────────────────────────────────

GRANT SELECT, INSERT, UPDATE ON public.bitcoin_sweep_runs TO fiatless_runtime;
GRANT SELECT, INSERT ON public.bitcoin_sweep_intents TO fiatless_runtime;
GRANT SELECT, INSERT ON public.bitcoin_sweep_transaction_links TO fiatless_runtime;

-- NO fiatless_admin grant. AdminForth surfaces no Bitcoin sweep resource, and
-- TestDatabaseRoleBoundaryMatchesAdminForthResources asserts the admin role
-- reads exactly what AdminForth exposes. Add the grant in the same change that
-- adds the resource, not before.

COMMIT;
