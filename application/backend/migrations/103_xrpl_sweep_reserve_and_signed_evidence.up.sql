-- Migration 103 — XRPL's account reserve, and its signed consolidation evidence.
--
-- Migration 102 taught the shared sweep schema an XRPL IDENTITY: base58check
-- addresses, a flat drops fee mode, the address lane mutex, and the signed
-- intent's protocol vocabulary. What it did not add is the two rows an XRPL
-- consolidation cannot exist without, and no other family's table can hold.
--
-- # 1. The reserve is not a fee, and it is not optional
--
-- Every other chain here lets an account spend to zero. The XRP Ledger does not:
-- an account must retain a BASE reserve to exist at all, plus an INCREMENT for
-- every ledger object it owns -- and a trust line is such an object. Sweeping a
-- deposit account to zero would not merely be rude, it would make the account
-- unusable and strand the trust lines its future deposits need. Worse, the
-- Payment would simply fail with tecINSUFFICIENT_RESERVE after burning its fee,
-- and a lane that retried it would burn the fee again every cycle.
--
-- The reserve is also AMENDABLE. Mainnet has lowered the base reserve twice, and
-- the increment with it. A hardcoded value that is too high strands XRP the
-- account may now spend; one that is too low lets this lane spend into the
-- reserve. So it is READ FROM THE LEDGER, per account, at the moment the balance
-- is observed -- server_state's validated_ledger reserve parameters together
-- with the account's own owner_count -- and recorded here as immutable evidence
-- pinned to that observation.
--
-- ## Why it rides in retain_amount_atomic rather than in a new column
--
-- Because that is what retain_amount_atomic MEANS: the part of the balance a
-- plan deliberately does not move. ck_evm_sweep_native_plans_outcome already
-- asserts `balance_ceiling = retain + maximum_fee + amount` for every fee mode
-- but Solana's, so putting the reserve there makes "never move XRP below the
-- reserve" an identity the existing money CHECK enforces, rather than a second
-- rule bolted on beside it that could drift.
--
-- What the existing CHECK cannot know is what the reserve WAS, because a CHECK
-- cannot read another table. That is what the trigger below is for, and it is
-- the guard the whole lane rests on: an XRPL native plan whose retain does not
-- cover the reserve its own observation recorded is REFUSED BY NAME, before it
-- can be reserved, signed or sent.
--
-- # 2. The signed evidence
--
-- XRPL is the best-protected of the five chains and needs both halves pinned:
-- the account SEQUENCE, which makes two signings mutually exclusive on chain,
-- and the LastLedgerSequence, which makes a non-inclusion PROVABLE once the
-- ingested chain passes it. Migration 102's trigger already refuses an intent
-- whose JSONB identity omits either. That is enough to VALIDATE a write and not
-- enough to QUERY one: a no-send proof has to compare a ledger index against the
-- validated head this deployment has ingested, and a predicate over
-- `protocol_identity ->> 'last_ledger_sequence'` compares TEXT, where '9' sorts
-- after '10'. Migrations 36 and 95 made exactly this argument for Tron and
-- Solana; the reasoning transfers unchanged.
--
-- This migration adds the ROW and not the exit, for the same reason 95 did. The
-- expired_unsent proof lives in protect_evm_sweep_leg_execution, which reads
-- tron_sweep_transaction_intents by name; teaching it this family's proof is
-- separate work with its own review. Until it lands, an XRPL consolidation that
-- never lands keeps its fee hold -- which is why the lane refuses to compose on
-- mainnet (internal/app/chains/xrpl.go). Writing this row NOW is what makes that
-- later work a trigger change rather than a data migration over signed evidence.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 103 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Sessions FIRST, matching migrations 27, 28, 30, 33, 34, 36, 86, 95 and 102. A
-- live queue writer holds chain policy in RowShare and then reaches into the
-- execution tables through its insert trigger, so a schema change that grabs an
-- execution table before evm_sweep_sessions closes that cycle and is killed as a
-- deadlock rather than waiting cleanly.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_balance_observations IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_native_plans IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_signed_transaction_intents IN ACCESS EXCLUSIVE MODE;

-- ── 1. The observed account reserve ────────────────────────────────────────

CREATE TABLE public.xrpl_sweep_account_reserves (
    -- One row per BALANCE OBSERVATION, not per account. The reserve moves with
    -- the account's owner_count and with network amendments, so a plan must be
    -- built against the reserve that was true at the moment its balance was
    -- read. A per-account table -- xrpl_account_reserves, which migration 93
    -- already provides for the withdrawal lane -- is a MOVING value, and a plan
    -- replay against it would recompute a different retain than the one it
    -- committed and refuse its own evidence as a conflict.
    balance_observation_id UUID PRIMARY KEY,
    evm_sweep_item_id UUID NOT NULL,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,

    -- The account the reserve belongs to. Case significant base58check, never
    -- folded, with the same two exclusions migration 102 hoisted: ACCOUNT_ZERO
    -- and ACCOUNT_ONE are inside the length band, so nothing but naming them
    -- keeps them out.
    account_address TEXT NOT NULL CHECK (
        account_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$' AND
        account_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp' AND
        account_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'
    ),

    -- What the account held, in drops, as the node reported it. The ceiling is
    -- the protocol's fixed total supply.
    xrp_balance_drops BIGINT NOT NULL CHECK (
        xrp_balance_drops >= 0 AND xrp_balance_drops <= 100000000000000000
    ),
    -- How many reserve-bearing objects the account owns. Every trust line is
    -- one, which is why an account holding issued currencies has a larger
    -- reserve than an empty one.
    owner_count INTEGER NOT NULL CHECK (owner_count >= 0 AND owner_count <= 4294967295),

    -- The network's parameters AS OBSERVED. Both are read from server_state's
    -- validated_ledger, which reports drops as INTEGERS -- server_info reports
    -- reserve_base_xrp as a JSON number of XRP, and multiplying a float by a
    -- million is how a reserve ends up off by one drop in the direction that
    -- matters.
    reserve_base_drops BIGINT NOT NULL CHECK (reserve_base_drops > 0),
    reserve_increment_drops BIGINT NOT NULL CHECK (reserve_increment_drops > 0),

    -- The total, GENERATED rather than written.
    --
    -- This is the number every consumer compares against, and it is derived by
    -- the database from the three columns above precisely so no writer can
    -- supply a total that disagrees with its own parts. A hand-written total is
    -- the same defect as a hand-set fee policy digest: it stays put while the
    -- values it claims to summarise move underneath it.
    reserve_drops BIGINT NOT NULL
        GENERATED ALWAYS AS (
            reserve_base_drops + owner_count::bigint * reserve_increment_drops
        ) STORED,

    -- The validated ledger the reading came from. It is recorded so an operator
    -- can tell how old the reserve behind a plan is without joining back through
    -- the observation.
    observed_ledger BIGINT NOT NULL CHECK (
        observed_ledger > 0 AND observed_ledger <= 4294967295
    ),

    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT fk_xrpl_sweep_account_reserves_observation
        FOREIGN KEY (balance_observation_id, evm_sweep_item_id, blockchain_id)
        REFERENCES public.evm_sweep_balance_observations(
            id, evm_sweep_item_id, blockchain_id
        )
        ON DELETE RESTRICT
);

COMMENT ON TABLE public.xrpl_sweep_account_reserves IS
    'Immutable XRP reserve evidence for one sweep balance observation: what the account held, how many objects it owned, and the network parameters, all read together.';

CREATE INDEX idx_xrpl_sweep_account_reserves_account
    ON public.xrpl_sweep_account_reserves (blockchain_id, account_address);

-- The reserve row must describe the observation it is attached to, and that
-- observation must be on an XRPL network.
--
-- Without the first, a plan could be built against the reserve of a DIFFERENT
-- account -- and since the plan's own retain is what the guard below compares,
-- the wrong reserve is exactly a sweep that breaches the right one. Without the
-- second, an EVM or Tron observation could acquire a reserve it does not have,
-- and the guard below would then start refusing plans on a chain that has no
-- reserve at all.
CREATE FUNCTION public.validate_new_xrpl_sweep_account_reserve()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    observation_address TEXT;
    network_namespace TEXT;
BEGIN
    SELECT observation.source_address
      INTO observation_address
      FROM public.evm_sweep_balance_observations AS observation
     WHERE observation.id = NEW.balance_observation_id
       AND observation.evm_sweep_item_id = NEW.evm_sweep_item_id
       AND observation.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'an XRPL sweep reserve record requires its balance observation'
            USING ERRCODE = '23503';
    END IF;
    -- Compared EXACTLY. XRPL addresses are case-significant base58check, so
    -- folding either side would produce a string no valid address equals and the
    -- mismatch would go unnoticed until a plan was already committed.
    IF observation_address IS DISTINCT FROM NEW.account_address THEN
        RAISE EXCEPTION 'an XRPL sweep reserve record must describe its observation''s account'
            USING ERRCODE = '23514';
    END IF;

    SELECT runtime.namespace
      INTO network_namespace
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'an XRPL sweep reserve record requires a runtime identity for the network'
            USING ERRCODE = '23503';
    END IF;
    IF network_namespace <> 'xrpl' THEN
        RAISE EXCEPTION 'an XRPL sweep reserve record cannot describe a % network', network_namespace
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER xrpl_sweep_account_reserves_validate
BEFORE INSERT ON public.xrpl_sweep_account_reserves
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_xrpl_sweep_account_reserve();

CREATE FUNCTION public.reject_xrpl_sweep_account_reserve_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    -- Immutable, unlike migration 93's per-account table, which deliberately
    -- moves forward. That one is a current-state cache the withdrawal lane
    -- refuses against; this one is EVIDENCE a plan was built from, and a plan is
    -- immutable. Letting it move would let a replay recompute a retain the
    -- committed plan does not carry.
    RAISE EXCEPTION 'XRPL sweep reserve observations are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER xrpl_sweep_account_reserves_immutable
BEFORE UPDATE OR DELETE ON public.xrpl_sweep_account_reserves
FOR EACH ROW
EXECUTE FUNCTION public.reject_xrpl_sweep_account_reserve_mutation();

-- ── 2. THE GUARD: a plan may not move XRP below the reserve ────────────────
--
-- This is the rule the whole lane exists to keep, and it lives in PostgreSQL
-- rather than in Go because Go is where it would be forgotten. Three things are
-- refused, each by its own message:
--
--   * an XRPL native plan with no reserve evidence at all. Fail closed: "we
--     never looked" must never read as "there is no reserve", which is the
--     fail-open every reserve check in this codebase is written to avoid.
--   * a reserve record describing a different account than the plan.
--   * a plan whose retain does not cover the reserve. That is the breach.
--
-- It applies to EVERY outcome, not only to a transfer. A skipped plan moves
-- nothing, so a short retain there is harmless money-wise -- and it is still
-- refused, because the row is immutable evidence of what the lane believed the
-- account had to keep, and evidence that understates the reserve is how the next
-- reader concludes the reserve was smaller than it was.
--
-- Non-XRPL networks return immediately. The lookup costs one indexed read per
-- plan insert on every chain, which is the price of the rule being unskippable.
CREATE FUNCTION public.enforce_xrpl_sweep_native_plan_reserve()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    network_namespace TEXT;
    reserve_account TEXT;
    required_drops BIGINT;
BEGIN
    SELECT runtime.namespace
      INTO network_namespace
      FROM public.chain_runtime_identities AS runtime
     WHERE runtime.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'an EVM sweep native plan requires a runtime identity for the network'
            USING ERRCODE = '23503';
    END IF;
    IF network_namespace <> 'xrpl' THEN
        RETURN NEW;
    END IF;

    -- An XRPL plan that quotes a fee must quote it in drops. Reaching here in
    -- another mode means the plan was priced by a planner that does not know
    -- this chain, and its maximum_fee is denominated in something the ledger
    -- will not charge.
    IF NEW.outcome = 'native_transfer' AND NEW.fee_mode <> 'xrpl_drops' THEN
        RAISE EXCEPTION 'an XRPL consolidation must be priced in drops, got fee mode %',
            NEW.fee_mode
            USING ERRCODE = '23514';
    END IF;

    SELECT reserve.account_address, reserve.reserve_drops
      INTO reserve_account, required_drops
      FROM public.xrpl_sweep_account_reserves AS reserve
     WHERE reserve.balance_observation_id = NEW.balance_observation_id
       AND reserve.evm_sweep_item_id = NEW.evm_sweep_item_id
       AND reserve.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION
            'an XRPL consolidation plan requires the account reserve its balance observation recorded'
            USING ERRCODE = '23503';
    END IF;
    IF reserve_account IS DISTINCT FROM NEW.source_address THEN
        RAISE EXCEPTION
            'an XRPL consolidation plan for % carries the reserve of %',
            NEW.source_address, reserve_account
            USING ERRCODE = '23514';
    END IF;
    IF NEW.retain_amount_atomic < required_drops THEN
        RAISE EXCEPTION
            'an XRPL consolidation may not move XRP below the account reserve: % owes % drops of reserve and the plan retains only %',
            NEW.source_address, required_drops, NEW.retain_amount_atomic
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- Named so it sorts AFTER evm_sweep_native_plans_chain_identity, which is not
-- decoration: PostgreSQL fires BEFORE-row triggers in name order, and the chain
-- identity pairing is the check that proves this row's fence and namespace agree
-- at all. Running the reserve guard first would report a missing reserve for a
-- plan whose real fault is that it is on the wrong chain.
CREATE TRIGGER evm_sweep_native_plans_xrpl_reserve
BEFORE INSERT ON public.evm_sweep_native_plans
FOR EACH ROW
EXECUTE FUNCTION public.enforce_xrpl_sweep_native_plan_reserve();

-- ── 3. The signed consolidation's replay fence ─────────────────────────────
--
-- Shaped after tron_sweep_transaction_intents (migration 36) and
-- solana_sweep_transaction_intents (migration 95). They stay separate tables
-- rather than one shared one because the columns are not the same facts: Tron
-- pins a reference block and a wall-clock expiration, Solana a blockhash and a
-- block height, XRPL a per-account sequence and a ledger index. A shared table
-- would have to make every set nullable, and a nullable proof column is a proof
-- that can be absent.
CREATE TABLE public.xrpl_sweep_transaction_intents (
    signed_transaction_intent_id UUID PRIMARY KEY,
    evm_sweep_leg_execution_id UUID NOT NULL,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,

    -- The account that signed and that pays. On XRPL the fee payer IS the
    -- sender, unlike Solana, so this is also the address canonical ingestion
    -- records as sender_address and the address settlement compares against.
    source_address TEXT NOT NULL CHECK (
        source_address ~ '^r[1-9A-HJ-NP-Za-km-z]{24,34}$' AND
        source_address <> 'rrrrrrrrrrrrrrrrrrrrrhoLvTp' AND
        source_address <> 'rrrrrrrrrrrrrrrrrrrrBZbvji'
    ),

    -- The sequence this transaction consumes. A uint32 on the wire, so the
    -- ceiling is stated rather than left to BIGINT's range.
    account_sequence BIGINT NOT NULL CHECK (
        account_sequence > 0 AND account_sequence <= 4294967295
    ),
    -- The validated ledger the sequence was read at, and the last ledger the
    -- transaction may be included in.
    signed_at_ledger BIGINT NOT NULL CHECK (
        signed_at_ledger > 0 AND signed_at_ledger <= 4294967295
    ),
    last_ledger_sequence BIGINT NOT NULL CHECK (
        last_ledger_sequence > 0 AND last_ledger_sequence <= 4294967295
    ),
    -- The window must be AHEAD of where it was signed. A LastLedgerSequence at
    -- or below the validated head is a transaction that can never be included,
    -- and persisting one would create immutable evidence of a send that cannot
    -- happen -- which the expired-unsent exit would then correctly, and
    -- pointlessly, terminalise one poll later.
    CONSTRAINT ck_xrpl_sweep_transaction_intents_window
        CHECK (last_ledger_sequence > signed_at_ledger),

    -- What the transaction offers to burn. XRPL burns the fee whether or not the
    -- payment succeeds, which is why a failed execution still settles fee-only.
    fee_drops BIGINT NOT NULL CHECK (fee_drops > 0),

    -- The transaction hash, denormalized from the intent so a proof reads one
    -- row, and CHECKed against the intent by the trigger below.
    --
    -- 64 hex characters: an XRPL transaction id is a 32-byte SHA-512Half, the
    -- same width as an EVM hash, which is why migration 102 changed no hash
    -- CHECK at all. The 0x prefix is this deployment's ONE spelling --
    -- xrploutbound.NormalizeHash lowercases rippled's uppercase bare hex and
    -- prefixes it before it reaches any table -- and a bare-hex alternative here
    -- would be a second spelling of one identity, which is how a settlement
    -- fails to find its own transaction.
    transaction_hash TEXT NOT NULL CHECK (
        transaction_hash ~ '^0x[0-9a-f]{64}$' AND
        transaction_hash <> '0x' || repeat('0', 64)
    ),

    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT uq_xrpl_sweep_transaction_intents_identity
        UNIQUE (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id),
    CONSTRAINT fk_xrpl_sweep_transaction_intents_intent
        FOREIGN KEY (
            signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id
        )
        REFERENCES public.evm_sweep_signed_transaction_intents(
            id, evm_sweep_leg_execution_id, blockchain_id
        )
        ON DELETE RESTRICT
);

-- The index the no-send proof will scan. Created now, with the table, because
-- adding it later would need an ACCESS EXCLUSIVE lock on a table that by then
-- holds signed money evidence.
CREATE INDEX idx_xrpl_sweep_transaction_intents_window
    ON public.xrpl_sweep_transaction_intents (blockchain_id, last_ledger_sequence);

-- The sidecar's hash must be the intent's hash, the intent must be an XRPL one,
-- and the two copies of the replay fence must agree. Without the first, a proof
-- would look for the wrong transaction on the ledger and find nothing -- which is
-- indistinguishable from a genuine non-inclusion. Without the second, a Tron,
-- EVM or Solana intent could acquire a sequence it never signed. Without the
-- third, the expired-unsent exit would fire against a window the signed bytes do
-- not have.
CREATE FUNCTION public.validate_new_xrpl_sweep_transaction_intent()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    intent_hash TEXT;
    intent_protocol TEXT;
    intent_sequence TEXT;
    intent_last_ledger TEXT;
    intent_from TEXT;
BEGIN
    SELECT intent.tx_hash, intent.protocol,
           intent.protocol_identity ->> 'account_sequence',
           intent.protocol_identity ->> 'last_ledger_sequence',
           intent.protocol_identity ->> 'from_address'
      INTO intent_hash, intent_protocol, intent_sequence,
           intent_last_ledger, intent_from
      FROM public.evm_sweep_signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'an XRPL sweep intent record requires its signed intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'xrpl' THEN
        RAISE EXCEPTION 'an XRPL sweep intent record cannot describe a % intent',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_hash IS DISTINCT FROM NEW.transaction_hash THEN
        RAISE EXCEPTION 'an XRPL sweep intent record must carry its signed intent hash'
            USING ERRCODE = '23514';
    END IF;
    IF intent_from IS DISTINCT FROM NEW.source_address THEN
        RAISE EXCEPTION 'an XRPL sweep intent record must carry its signed source address'
            USING ERRCODE = '23514';
    END IF;
    -- Written by one statement pair from one signed transaction, so a
    -- disagreement means a bug rather than a race -- and the consequence of
    -- letting it through is that the no-send proof fires against a window the
    -- signed bytes do not have.
    IF intent_sequence IS DISTINCT FROM NEW.account_sequence::text THEN
        RAISE EXCEPTION 'an XRPL sweep intent record must carry its signed account sequence'
            USING ERRCODE = '23514';
    END IF;
    IF intent_last_ledger IS DISTINCT FROM NEW.last_ledger_sequence::text THEN
        RAISE EXCEPTION 'an XRPL sweep intent record must carry its signed last ledger sequence'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER xrpl_sweep_transaction_intents_validate
BEFORE INSERT ON public.xrpl_sweep_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_xrpl_sweep_transaction_intent();

CREATE FUNCTION public.reject_xrpl_sweep_transaction_intent_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    RAISE EXCEPTION 'XRPL sweep transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER xrpl_sweep_transaction_intents_immutable
BEFORE UPDATE OR DELETE ON public.xrpl_sweep_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.reject_xrpl_sweep_transaction_intent_mutation();

-- ── 4. Role grants ─────────────────────────────────────────────────────────
--
-- Every INSERT grant names created_at even though it is defaulted: a role with
-- no grant on a defaulted column cannot insert the row at all on some PostgreSQL
-- paths, which is a failure that names a permission rather than a column and
-- cost this project a debugging session once already.
--
-- reserve_drops is deliberately ABSENT from the reserve grant. It is
-- GENERATED ALWAYS, so naming it would make every insert fail with 428C9; the
-- database computes it, which is the whole point.
GRANT SELECT ON public.xrpl_sweep_account_reserves TO fiatless_runtime;
GRANT SELECT ON public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;
GRANT INSERT (
    balance_observation_id, evm_sweep_item_id, blockchain_id, account_address,
    xrp_balance_drops, owner_count, reserve_base_drops, reserve_increment_drops,
    observed_ledger, created_at
) ON public.xrpl_sweep_account_reserves TO fiatless_sweep_writer;

GRANT SELECT ON public.xrpl_sweep_transaction_intents TO fiatless_runtime;
GRANT SELECT ON public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;
GRANT INSERT (
    signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id,
    source_address, account_sequence, signed_at_ledger, last_ledger_sequence,
    fee_drops, transaction_hash, created_at
) ON public.xrpl_sweep_transaction_intents TO fiatless_sweep_writer;

COMMIT;
