-- Migration 36 — the sweep lane gets a terminal exit for bytes that expired.
--
-- Migrations 34 and 35 taught planning and signing about a protocol that is not
-- EVM. This one closes the lifecycle, and it must land before any non-EVM sweep
-- is ENABLED, not merely before one is written. The reason is a fee hold:
--
--   A Tron sweep signs, broadcasts, and the transaction is never included. The
--   expiration inside the signed bytes passes. There is no `signing -> queued`
--   transition and no terminal a committed execution may reach, so the leg sits
--   in `signing` forever and its fee reservation stays `active` forever. That
--   hold feeds `active_project_asset_holds`, which feeds BOTH the customer's
--   available-balance projection and the outbound solvency gate -- so one
--   unincluded Tron sweep would permanently understate a project's balance and
--   permanently shrink what it is allowed to withdraw.
--
-- The exit is `expired_unsent`, and it is sound for exactly one reason: on a
-- protocol whose signed bytes carry an expiration, that expiration passing
-- without inclusion is a DEFINITIVE proof the bytes can never be included.
-- Bitcoin has the same property through its chosen input set; EVM has no such
-- property at all, which is why the guard refuses any nonce-bearing execution.
--
-- Three surfaces, in dependency order:
--
--   1. The hash and address CHECKs migration 34 could not reach, because they
--      live on tables migrations 26-30 created (execution, intent, attempt,
--      link, reorg case) rather than on the planning tables.
--   2. `tron_sweep_transaction_intents`, the typed sidecar. The expiration must
--      be a real TIMESTAMPTZ column and not a JSONB field, because the no-send
--      proof is a trigger predicate and a predicate over `->> 'expiration_ms'`
--      would compare text.
--   3. `expired_unsent` on the execution and its allocation, plus the six
--      functions that decide whether a lifecycle is coherent.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 36 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Session-first, matching migrations 27, 28, 30, 33 and 34.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_fee_reservations IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_leg_executions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_nonce_allocations IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_signed_transaction_intents IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_broadcast_attempts IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_transaction_links IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_canonical_reorg_cases IN ACCESS EXCLUSIVE MODE;

-- ── 1. The shapes migration 34 could not reach ─────────────────────────────
--
-- Located by expression rather than by name for the same reason migration 34
-- did it: these CHECKs were written inline in a CREATE TABLE, so their names
-- are PostgreSQL-generated and are not part of any migration's text. Matching
-- on the expression and asserting exactly one hit is what makes the rewrite
-- safe -- a silent zero-match here would leave a 0x-only regex in place and
-- every Tron sweep would fail at INSERT with a constraint the operator cannot
-- find in any migration file.
CREATE OR REPLACE FUNCTION pg_temp.replace_shape_check(
    target_table TEXT,
    needle TEXT,
    new_name TEXT,
    new_expression TEXT
)
RETURNS void
LANGUAGE plpgsql
AS $helper$
DECLARE
    located TEXT;
    hits INTEGER;
BEGIN
    SELECT count(*), min(constraint_row.conname)
      INTO hits, located
      FROM pg_constraint AS constraint_row
      JOIN pg_class AS relation ON relation.oid = constraint_row.conrelid
      JOIN pg_namespace AS schema_row ON schema_row.oid = relation.relnamespace
     WHERE schema_row.nspname = 'public'
       AND relation.relname = target_table
       AND constraint_row.contype = 'c'
       AND pg_get_constraintdef(constraint_row.oid) LIKE '%' || needle || '%';
    IF hits <> 1 THEN
        RAISE EXCEPTION
            'migration 36 expected exactly one CHECK on % matching %, found %',
            target_table, needle, hits
            USING ERRCODE = '23514';
    END IF;
    EXECUTE format('ALTER TABLE public.%I DROP CONSTRAINT %I',
                   target_table, located);
    EXECUTE format('ALTER TABLE public.%I ADD CONSTRAINT %I CHECK (%s)',
                   target_table, new_name, new_expression);
END;
$helper$;

-- Hashes need NO widening, and this is worth stating rather than leaving as an
-- absence.
--
-- Tron's own RPC returns a bare 64-hex block id and transaction id, so a shape
-- union looks obviously necessary. It is not: this deployment normalizes every
-- hash to the 0x-prefixed form before it reaches the database. See
-- internal/chainsync/tron/rpc_source.go (`"0x" + hex.EncodeToString(...)`, both
-- the block hash and the tx hash) and internal/tronoutbound/builder.go, which
-- has shipped Tron withdrawals against the 0x-only CHECK on
-- signed_transaction_intents.tx_hash since migration 32.
--
-- Adding a bare-hex alternative would therefore have been actively harmful, not
-- merely redundant: it would admit a second spelling of the same hash, and a row
-- stored in the bare form could never be joined to chain_blocks or
-- chain_transactions, which hold only the prefixed form. Two spellings of one
-- identity is how a settlement fails to find its own transaction.

-- Addresses. Each rewrite preserves the burn exclusion AND, where the original
-- had one, `destination_address <> source_address`. That second clause is the
-- one a careless regex widening eats, and losing it would let a sweep plan a
-- transfer from an address to itself -- which spends a fee to move nothing.
DO $$
DECLARE
    evm_address TEXT := $x$(%1$I ~ '^0x[0-9a-f]{40}$' AND %1$I <> '0x0000000000000000000000000000000000000000')$x$;
    tron_address TEXT := $x$(%1$I ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$' AND %1$I <> 'T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb')$x$;
    shape TEXT;
    target RECORD;
BEGIN
    FOR target IN
        SELECT *
          FROM (VALUES
              ('evm_sweep_leg_executions', 'source_address', FALSE),
              ('evm_sweep_leg_executions', 'destination_address', TRUE),
              ('evm_sweep_transaction_links', 'source_address', FALSE),
              ('evm_sweep_transaction_links', 'destination_address', TRUE),
              ('evm_sweep_canonical_reorg_cases', 'source_address', FALSE),
              ('evm_sweep_canonical_reorg_cases', 'destination_address', TRUE)
          ) AS t(table_name, column_name, distinct_from_source)
    LOOP
        shape := '(' ||
            format(evm_address, target.column_name) || ' OR ' ||
            format(tron_address, target.column_name) || ')';
        IF target.distinct_from_source THEN
            shape := shape || ' AND ' ||
                format('%I <> source_address', target.column_name);
        END IF;
        PERFORM pg_temp.replace_shape_check(
            target.table_name,
            format($x$%s ~ '^0x[0-9a-f]{40}$'$x$, target.column_name),
            'ck_' || target.table_name || '_' || target.column_name || '_shape',
            shape);
    END LOOP;
END;
$$;

-- The reorg case's source_address CHECK had no burn exclusion (migration 30
-- wrote a bare regex). The union above adds one, which is a tightening: a burn
-- address can never be a sweep source, so no reachable row loses a home.

-- ── 2. The typed protocol sidecar ──────────────────────────────────────────
--
-- Shaped after `tron_transaction_intents` from migration 32, which does the
-- same job for withdrawals. The two stay separate tables rather than one shared
-- one because they hang off different intent tables with different composite
-- foreign keys, and a shared table would have to make both parents nullable --
-- which is how a MATCH SIMPLE composite FK ends up silently skipped entirely.
CREATE TABLE public.tron_sweep_transaction_intents (
    signed_transaction_intent_id UUID PRIMARY KEY,
    evm_sweep_leg_execution_id UUID NOT NULL,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,
    -- The reference block the signed bytes commit to. Tron rejects a
    -- transaction whose reference block is not on the node's chain, so this is
    -- also what binds a send to a specific fork.
    ref_block_number BIGINT NOT NULL CHECK (ref_block_number >= 0),
    ref_block_bytes BYTEA NOT NULL CHECK (octet_length(ref_block_bytes) = 2),
    ref_block_hash BYTEA NOT NULL CHECK (octet_length(ref_block_hash) = 8),
    -- Both are inside the signed bytes; neither can be adjusted after signing.
    transaction_timestamp TIMESTAMPTZ(6) NOT NULL,
    expiration TIMESTAMPTZ(6) NOT NULL,
    -- The transaction hash, denormalized from the intent so the no-send proof
    -- reads one row, and CHECKed against the intent by trigger below.
    --
    -- 0x-prefixed, matching the intent it must equal and matching
    -- chain_transactions, which the no-send proof queries. A bare-hex CHECK here
    -- would contradict that trigger outright -- the two rules would be mutually
    -- unsatisfiable and no sidecar row could ever be inserted, which would make
    -- the expired_unsent exit permanently unreachable.
    transaction_hash TEXT NOT NULL CHECK (
        transaction_hash ~ '^0x[0-9a-f]{64}$' AND
        transaction_hash <> '0x0000000000000000000000000000000000000000000000000000000000000000'
    ),
    -- Energy ceiling for a TRC-20 call, in SUN. Zero for a plain TRX transfer,
    -- which spends bandwidth rather than energy.
    fee_limit_sun BIGINT NOT NULL CHECK (fee_limit_sun >= 0),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_tron_sweep_transaction_intents_identity
        UNIQUE (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id),
    CONSTRAINT fk_tron_sweep_transaction_intents_intent
        FOREIGN KEY (
            signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id
        )
        REFERENCES public.evm_sweep_signed_transaction_intents(
            id, evm_sweep_leg_execution_id, blockchain_id
        )
        ON DELETE RESTRICT,
    -- Tron's own ceiling. A longer window would leave a signed transaction
    -- spendable for longer than the protocol permits and would make the no-send
    -- proof unreachable in practice.
    CONSTRAINT ck_tron_sweep_transaction_intents_window CHECK (
        expiration > transaction_timestamp AND
        expiration <= transaction_timestamp + INTERVAL '24 hours'
    ),
    CHECK (transaction_timestamp >= created_at - INTERVAL '10 minutes')
);

CREATE INDEX idx_tron_sweep_transaction_intents_expiration
    ON public.tron_sweep_transaction_intents (blockchain_id, expiration);

-- The sidecar's hash must be the intent's hash. Without this the no-send proof
-- would look for the wrong transaction on the chain and find nothing, which is
-- indistinguishable from a genuine no-send.
CREATE FUNCTION public.validate_new_tron_sweep_transaction_intent()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    intent_hash TEXT;
    intent_protocol TEXT;
BEGIN
    SELECT intent.tx_hash, intent.protocol
      INTO intent_hash, intent_protocol
      FROM public.evm_sweep_signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'a Tron sweep intent record requires its signed intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'tron' THEN
        RAISE EXCEPTION 'a Tron sweep intent record cannot describe a % intent',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_hash IS DISTINCT FROM NEW.transaction_hash THEN
        RAISE EXCEPTION 'a Tron sweep intent record must carry its signed intent hash'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER tron_sweep_transaction_intents_validate
BEFORE INSERT ON public.tron_sweep_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_tron_sweep_transaction_intent();

CREATE FUNCTION public.reject_tron_sweep_transaction_intent_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    RAISE EXCEPTION 'Tron sweep transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER tron_sweep_transaction_intents_immutable
BEFORE UPDATE OR DELETE ON public.tron_sweep_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.reject_tron_sweep_transaction_intent_mutation();

GRANT SELECT ON public.tron_sweep_transaction_intents TO fiatless_runtime;
GRANT SELECT ON public.tron_sweep_transaction_intents TO fiatless_sweep_writer;
GRANT INSERT (
    signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id,
    ref_block_number, ref_block_bytes, ref_block_hash, transaction_timestamp,
    expiration, transaction_hash, fee_limit_sun, created_at
) ON public.tron_sweep_transaction_intents TO fiatless_sweep_writer;

-- ── 3. The terminal itself ─────────────────────────────────────────────────
ALTER TABLE public.evm_sweep_leg_executions
    DROP CONSTRAINT ck_evm_sweep_leg_executions_status,
    ADD CONSTRAINT ck_evm_sweep_leg_executions_status CHECK (status IN (
        'queued','signing','broadcast','reconciliation_required',
        'failed','operator_attention','cancelled','settled','reorg_pending',
        'expired_unsent'
    ));

ALTER TABLE public.evm_sweep_nonce_allocations
    DROP CONSTRAINT evm_sweep_nonce_allocations_status_check,
    ADD CONSTRAINT evm_sweep_nonce_allocations_status_check CHECK (status IN (
        'allocated','signed','broadcast','reconciliation_required',
        'confirmed','replaced','operator_attention','expired_unsent'
    ));

-- `replaced` is deliberately NOT reused for this. It requires broadcast_at IS
-- NOT NULL -- an EVM invariant meaning "a replacement transaction superseded a
-- transaction that was sent" -- and a Tron intent can expire from `signed`,
-- having never been sent at all. Reusing it would have meant weakening a live
-- EVM invariant to fit a Tron case; a new status weakens nothing.
ALTER TABLE public.evm_sweep_nonce_allocations
    DROP CONSTRAINT ck_evm_sweep_nonce_allocations_lifecycle,
    ADD CONSTRAINT ck_evm_sweep_nonce_allocations_lifecycle CHECK (
        (
            status = 'allocated' AND signed_at IS NULL AND
            broadcast_at IS NULL AND terminal_at IS NULL
        ) OR (
            status = 'signed' AND signed_at IS NOT NULL AND
            broadcast_at IS NULL AND terminal_at IS NULL
        ) OR (
            status = 'broadcast' AND signed_at IS NOT NULL AND
            broadcast_at IS NOT NULL AND terminal_at IS NULL
        ) OR (
            status = 'reconciliation_required' AND signed_at IS NOT NULL AND
            terminal_at IS NULL
        ) OR (
            status IN ('confirmed','replaced') AND signed_at IS NOT NULL AND
            broadcast_at IS NOT NULL AND terminal_at IS NOT NULL
        ) OR (
            status = 'operator_attention' AND signed_at IS NOT NULL AND
            terminal_at IS NOT NULL
        ) OR (
            -- broadcast_at is deliberately unconstrained: whether the bytes
            -- were ever handed to a node is real information either way, and
            -- the expiration is what makes the outcome certain, not the send.
            status = 'expired_unsent' AND signed_at IS NOT NULL AND
            terminal_at IS NOT NULL
        )
    );

-- The hold's second release reason. Note the CHECK is a disjunction over the
-- whole (status, reason, released_by, terminal_at) tuple, so the new reason
-- carries the same evidence requirements as cancellation -- a named releaser
-- and a terminal timestamp -- rather than being a bare enum widening.
-- Restated from migration 28, not from migration 25: 28 added the `consumed`
-- arm AND threaded `settlement_posting_id IS NULL` through the other two.
-- Restating 25's shorter version would have let a released hold keep a
-- settlement posting, which is a fee that was both refunded and charged.
ALTER TABLE public.evm_sweep_fee_reservations
    DROP CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle,
    ADD CONSTRAINT ck_evm_sweep_fee_reservations_lifecycle CHECK (
        (
            status = 'active' AND
            release_reason_code IS NULL AND released_by IS NULL AND
            terminal_at IS NULL AND settlement_posting_id IS NULL
        ) OR (
            status = 'released' AND
            release_reason_code IN ('session_cancelled','expired_without_inclusion') AND
            released_by IS NOT NULL AND btrim(released_by) <> '' AND
            terminal_at IS NOT NULL AND updated_at >= terminal_at AND
            settlement_posting_id IS NULL
        ) OR (
            status = 'consumed' AND
            release_reason_code IS NULL AND released_by IS NULL AND
            terminal_at IS NOT NULL AND updated_at >= terminal_at AND
            settlement_posting_id IS NOT NULL
        )
    );

-- ── 4. The six lifecycle functions ─────────────────────────────────────────
--
-- Each is restated IN FULL from its live definition. CREATE OR REPLACE
-- FUNCTION replaces the whole body, so restating only the half that changed is
-- how a guard gets deleted with no error anywhere -- the exact hazard migration
-- 35 nearly shipped. The bodies below were extracted verbatim from migrations
-- 26, 28, 30 and 33 and edited only at the points this migration is about.

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_nonce_allocation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep nonce allocations cannot be deleted or reused'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.nonce_state_id IS DISTINCT FROM OLD.nonce_state_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.address IS DISTINCT FROM OLD.address OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.execution_fencing_token IS DISTINCT FROM OLD.execution_fencing_token OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.nonce IS DISTINCT FROM OLD.nonce OR
       NEW.allocation_fencing_token IS DISTINCT FROM OLD.allocation_fencing_token OR
       NEW.allocated_by IS DISTINCT FROM OLD.allocated_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation identity and fences are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep nonce allocation updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN (
           'confirmed','replaced','operator_attention','expired_unsent'
       ) AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep nonce allocations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.signed_at IS NOT NULL AND NEW.signed_at IS DISTINCT FROM OLD.signed_at THEN
        RAISE EXCEPTION 'EVM sweep allocation signed timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.broadcast_at IS NOT NULL AND
       NEW.broadcast_at IS DISTINCT FROM OLD.broadcast_at THEN
        RAISE EXCEPTION 'EVM sweep allocation broadcast timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.terminal_at IS NOT NULL AND
       NEW.terminal_at IS DISTINCT FROM OLD.terminal_at THEN
        RAISE EXCEPTION 'EVM sweep allocation terminal timestamp is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'allocated' AND
         NEW.status IN ('signed','reconciliation_required','operator_attention')) OR
        (OLD.status = 'signed' AND
         NEW.status IN (
             'broadcast','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN (
             'confirmed','replaced','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN (
             'signed','broadcast','confirmed','replaced','operator_attention',
             'expired_unsent'
         ))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep nonce allocation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_leg_execution()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    has_nonce_allocation BOOLEAN;
    has_signed_intent BOOLEAN;
    expired_intent_id UUID;
    expired_intent_hash TEXT;
    intent_expiration TIMESTAMPTZ;
    allocated_nonce NUMERIC;
    has_open_reorg_case BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep leg executions cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.fee_reservation_id IS DISTINCT FROM OLD.fee_reservation_id OR
       NEW.native_plan_id IS DISTINCT FROM OLD.native_plan_id OR
       NEW.erc20_plan_id IS DISTINCT FROM OLD.erc20_plan_id OR
       NEW.erc20_plan_leg_id IS DISTINCT FROM OLD.erc20_plan_leg_id OR
       NEW.plan_generation IS DISTINCT FROM OLD.plan_generation OR
       NEW.leg_ordinal IS DISTINCT FROM OLD.leg_ordinal OR
       NEW.kind IS DISTINCT FROM OLD.kind OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep leg execution identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep leg execution updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status IN (
           'failed','operator_attention','cancelled','expired_unsent'
       ) AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep leg executions are immutable'
            USING ERRCODE = '55000';
    END IF;
    -- `settled` stays terminal in every ordinary sense: the single exception is
    -- a canonical reorg that has already opened its own durable case, so a
    -- settled leg can never be re-opened by application code alone.
    IF OLD.status = 'settled' AND NEW.status IS NOT DISTINCT FROM OLD.status AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep leg executions are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'settled' AND NEW.status = 'reorg_pending' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_canonical_reorg_cases AS reorg
             WHERE reorg.evm_sweep_leg_execution_id = OLD.id
               AND reorg.status = 'open'
        ) INTO has_open_reorg_case;
        IF NOT has_open_reorg_case THEN
            RAISE EXCEPTION 'a settled EVM sweep leg can only move to reorg_pending under an open reorg case'
                USING ERRCODE = '55000';
        END IF;
    END IF;
    IF OLD.status = 'reorg_pending' AND NEW.status = 'settled' AND NOT EXISTS (
        SELECT 1
          FROM public.evm_sweep_canonical_reorg_cases AS reorg
         WHERE reorg.evm_sweep_leg_execution_id = OLD.id
           AND reorg.status = 'reappeared'
    ) THEN
        RAISE EXCEPTION 'a reorg_pending EVM sweep leg can only re-settle once its transaction reappeared'
            USING ERRCODE = '55000';
    END IF;
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_sweep_nonce_allocations AS allocation
         WHERE allocation.evm_sweep_leg_execution_id = OLD.id
           AND allocation.nonce IS NOT NULL
    ) INTO has_nonce_allocation;
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_sweep_signed_transaction_intents AS intent
         WHERE intent.evm_sweep_leg_execution_id = OLD.id
    ) INTO has_signed_intent;
    IF (has_nonce_allocation OR has_signed_intent) AND
       OLD.status = 'signing' AND (
        NEW.status IN ('failed','cancelled') OR
        (
            NEW.status = 'signing' AND (
                NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
                NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
                NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
                NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
                NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at
            )
        )
    ) THEN
        RAISE EXCEPTION 'committed sweep execution cannot be reclaimed, failed, or cancelled'
            USING ERRCODE = '55000';
    END IF;
    -- ── The no-send proof ──────────────────────────────────────────────
    --
    -- expired_unsent is the only terminal a committed execution may reach, and
    -- it exists for exactly one reason: on a protocol whose signed bytes carry
    -- an expiration, the passing of that expiration without inclusion is a
    -- DEFINITIVE proof that those bytes can never be included. EVM has no such
    -- field -- a signed EVM transaction is valid forever -- so an EVM leg must
    -- never reach here, and the nonce test below is what stops it. Removing
    -- that test would let an EVM leg release its fee hold and re-plan while the
    -- original signed transaction is still minable, which is a double spend.
    IF NEW.status = 'expired_unsent' AND OLD.status <> 'expired_unsent' THEN
        SELECT allocation.nonce, intent.id
          INTO allocated_nonce, expired_intent_id
          FROM public.evm_sweep_nonce_allocations AS allocation
          LEFT JOIN public.evm_sweep_signed_transaction_intents AS intent
            ON intent.evm_sweep_nonce_allocation_id = allocation.id
         WHERE allocation.evm_sweep_leg_execution_id = OLD.id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'an EVM sweep execution with no allocation cannot expire unsent'
                USING ERRCODE = '23514';
        END IF;
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'a nonce-bearing sweep execution has no expiration and cannot expire unsent'
                USING ERRCODE = '55000';
        END IF;
        IF expired_intent_id IS NULL THEN
            RAISE EXCEPTION 'an unsigned sweep execution cannot expire unsent'
                USING ERRCODE = '23514';
        END IF;
        SELECT sidecar.expiration, sidecar.transaction_hash
          INTO intent_expiration, expired_intent_hash
          FROM public.tron_sweep_transaction_intents AS sidecar
         WHERE sidecar.signed_transaction_intent_id = expired_intent_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'expiring a sweep intent unsent requires its protocol expiration record'
                USING ERRCODE = '23503';
        END IF;
        IF intent_expiration > clock_timestamp() THEN
            RAISE EXCEPTION 'a sweep intent that has not expired cannot be terminalized unsent'
                USING ERRCODE = '55000';
        END IF;
        -- A started attempt is a send this transaction does not own the
        -- outcome of. Terminalizing under it would race the worker that is
        -- still inside its RPC call.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = expired_intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'a sweep intent with a started broadcast attempt cannot expire unsent'
                USING ERRCODE = '40001';
        END IF;
        -- And the chain must not already hold it. Expiration proves it cannot
        -- be included FROM NOW ON; it says nothing about a block that already
        -- included it before the deadline.
        IF EXISTS (
            SELECT 1
              FROM public.chain_transactions AS chain_transaction
             WHERE chain_transaction.blockchain_id = OLD.blockchain_id
               AND chain_transaction.tx_hash = expired_intent_hash
               AND chain_transaction.state <> 'reverted'
        ) THEN
            RAISE EXCEPTION 'a sweep intent already on the chain cannot expire unsent'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND
         NEW.status IN ('signing','failed','cancelled')) OR
        (OLD.status = 'signing' AND
         NEW.status IN (
             'broadcast','reconciliation_required','failed',
             'operator_attention','cancelled','expired_unsent'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN (
             'settled','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN ('broadcast','operator_attention','expired_unsent')) OR
        (OLD.status = 'settled' AND NEW.status = 'reorg_pending') OR
        (OLD.status = 'reorg_pending' AND
         NEW.status IN ('settled','operator_attention'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep leg execution status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF OLD.status = 'signing' THEN
            IF NEW.lease_owner IS NOT DISTINCT FROM OLD.lease_owner AND
               NEW.lease_acquired_at IS NOT DISTINCT FROM OLD.lease_acquired_at AND
               NEW.lease_fencing_token = OLD.lease_fencing_token AND
               NEW.attempt_count = OLD.attempt_count AND
               NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
               OLD.lease_expires_at > clock_timestamp() AND
               NEW.lease_expires_at >= OLD.lease_expires_at AND
               NEW.lease_expires_at > clock_timestamp() THEN
                NULL; -- A live owner may only extend, never shorten, its lease.
            ELSIF NOT has_nonce_allocation AND NOT has_signed_intent AND
                  OLD.lease_expires_at <= clock_timestamp() AND
                  NEW.lease_fencing_token = OLD.lease_fencing_token + 1 AND
                  NEW.attempt_count = OLD.attempt_count + 1 AND
                  NEW.lease_acquired_at >= OLD.lease_expires_at AND
                  NEW.lease_expires_at > NEW.lease_acquired_at AND
                  NEW.last_attempt_at IS NOT DISTINCT FROM NEW.lease_acquired_at AND
                  NEW.updated_at >= NEW.lease_acquired_at THEN
                NULL; -- An expired, evidence-free preparation may be reclaimed.
            ELSE
                RAISE EXCEPTION 'invalid EVM sweep signing lease renewal or reclaim'
                    USING ERRCODE = '40001';
            END IF;
        ELSIF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
              NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
              NEW.lease_expires_at IS DISTINCT FROM OLD.lease_expires_at OR
              NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
              NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
              NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep execution ownership can change only through a fenced claim'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'queued' AND NEW.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.lease_acquired_at IS NULL OR
           NEW.lease_expires_at <= NEW.lease_acquired_at OR
           NEW.last_attempt_at IS DISTINCT FROM NEW.lease_acquired_at OR
           NEW.updated_at < NEW.lease_acquired_at THEN
            RAISE EXCEPTION 'EVM sweep preparation claim requires exact next fence and attempt'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep signing completion cannot rewrite its claim fence'
                USING ERRCODE = '40001';
        END IF;
        IF NEW.status IN ('failed','cancelled') AND has_nonce_allocation THEN
            RAISE EXCEPTION 'nonce-bearing EVM sweep execution cannot be failed or cancelled'
                USING ERRCODE = '55000';
        END IF;
    ELSIF NEW.lease_fencing_token <> OLD.lease_fencing_token OR
          NEW.attempt_count <> OLD.attempt_count OR
          NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
        RAISE EXCEPTION 'EVM sweep lifecycle transition cannot rewrite its claim fence'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_fee_reservation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    locked_account UUID;
    settled_total NUMERIC;
    settled_count INTEGER;
    completing_count INTEGER;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep fee reservations cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.native_chain_asset_id IS DISTINCT FROM OLD.native_chain_asset_id OR
       NEW.project_asset_account_id IS DISTINCT FROM OLD.project_asset_account_id OR
       NEW.native_plan_id IS DISTINCT FROM OLD.native_plan_id OR
       NEW.erc20_plan_id IS DISTINCT FROM OLD.erc20_plan_id OR
       NEW.plan_generation IS DISTINCT FROM OLD.plan_generation OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
       NEW.reservation_token IS DISTINCT FROM OLD.reservation_token OR
       NEW.reserved_by IS DISTINCT FROM OLD.reserved_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep fee reservation identity and amount are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status IN ('released','consumed') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep fee reservations are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'active EVM sweep fee reservations change only by release or settlement'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (
            OLD.status = 'active' AND NEW.status = 'released' AND
            NEW.release_reason_code IN (
                'session_cancelled','expired_without_inclusion'
            ) AND
            NEW.released_by IS NOT NULL AND btrim(NEW.released_by) <> '' AND
            NEW.terminal_at IS NOT NULL
        ) OR (
            OLD.status = 'active' AND NEW.status = 'consumed' AND
            NEW.settlement_posting_id IS NOT NULL AND
            NEW.terminal_at IS NOT NULL
        )
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep fee reservation transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status = 'consumed' THEN
        SELECT COALESCE(sum(settlement.amount), 0), count(*)
          INTO settled_total, settled_count
          FROM public.evm_sweep_fee_settlements AS settlement
         WHERE settlement.fee_reservation_id = NEW.id;
        -- The completing posting must be one of this hold's own fee
        -- settlements, so a hold can never be closed against a stranger.
        SELECT count(*) INTO completing_count
          FROM public.evm_sweep_fee_settlements AS settlement
         WHERE settlement.fee_reservation_id = NEW.id
           AND settlement.project_asset_posting_id = NEW.settlement_posting_id;
        IF settled_count = 0 OR completing_count <> 1 OR
           settled_total > NEW.amount THEN
            RAISE EXCEPTION 'consumed EVM sweep fee reservation requires its own fee settlements within the reserved maximum'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT account.id
      INTO locked_account
      FROM public.project_asset_accounts AS account
     WHERE account.id = OLD.project_asset_account_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep fee reservation account disappeared'
            USING ERRCODE = '23503';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.assert_evm_sweep_broadcast_state_consistency(
    checked_execution_id UUID
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    execution_status TEXT;
    intent_id UUID;
    allocation_status TEXT;
    initial_attempt_status TEXT;
    case_id UUID;
    case_status TEXT;
    case_fence BIGINT;
    -- Named distinctly from evm_sweep_reconciliation_cases.resolution_code so
    -- plpgsql cannot resolve the SELECT list ambiguously (SQLSTATE 42702).
    case_resolution_code TEXT;
    has_unresolved_reorg_case BOOLEAN;
BEGIN
    IF checked_execution_id IS NULL THEN
        RAISE EXCEPTION 'EVM sweep broadcast consistency requires an execution'
            USING ERRCODE = '23503';
    END IF;

    SELECT status
      INTO execution_status
      FROM public.evm_sweep_leg_executions
     WHERE id = checked_execution_id;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    SELECT intent.id, allocation.status
      INTO intent_id, allocation_status
      FROM public.evm_sweep_signed_transaction_intents AS intent
      JOIN public.evm_sweep_nonce_allocations AS allocation
        ON allocation.id = intent.evm_sweep_nonce_allocation_id
       AND allocation.evm_sweep_leg_execution_id =
           intent.evm_sweep_leg_execution_id
       AND allocation.blockchain_id = intent.blockchain_id
     WHERE intent.evm_sweep_leg_execution_id = checked_execution_id
     ORDER BY intent.signing_generation DESC
     LIMIT 1;
    IF NOT FOUND THEN
        RETURN;
    END IF;

    IF (
        SELECT count(*)
          FROM public.evm_sweep_signed_transaction_intents
         WHERE evm_sweep_leg_execution_id = checked_execution_id
    ) <> 1 THEN
        RAISE EXCEPTION 'EVM sweep v1 execution requires exactly one immutable signed intent'
            USING ERRCODE = '23514';
    END IF;

    SELECT status
      INTO initial_attempt_status
      FROM public.evm_sweep_broadcast_attempts
     WHERE signed_transaction_intent_id = intent_id
       AND reconciliation_case_id IS NULL;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'signed EVM sweep intent requires one initial durable broadcast attempt'
            USING ERRCODE = '23514';
    END IF;

    SELECT id, status, lease_fencing_token, resolution_code
      INTO case_id, case_status, case_fence, case_resolution_code
      FROM public.evm_sweep_reconciliation_cases
     WHERE signed_transaction_intent_id = intent_id;

    IF execution_status = 'signing' AND allocation_status = 'signed' THEN
        IF initial_attempt_status <> 'started' OR case_id IS NOT NULL THEN
            RAISE EXCEPTION 'prepared EVM sweep state requires one started initial attempt and no reconciliation'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'broadcast' AND
          allocation_status = 'broadcast' THEN
        IF case_id IS NULL THEN
            IF initial_attempt_status <> 'accepted' THEN
                RAISE EXCEPTION 'broadcast EVM sweep state requires its accepted initial attempt'
                    USING ERRCODE = '23514';
            END IF;
        ELSIF case_status <> 'resolved' OR
              initial_attempt_status NOT IN ('rejected','ambiguous') OR
              EXISTS (
                  SELECT 1
                    FROM public.evm_sweep_broadcast_attempts AS attempt
                   WHERE attempt.signed_transaction_intent_id = intent_id
                     AND attempt.status = 'started'
              ) OR (
                  case_resolution_code = 'rebroadcast_accepted' AND NOT EXISTS (
                      SELECT 1
                        FROM public.evm_sweep_broadcast_attempts AS attempt
                       WHERE attempt.reconciliation_case_id = case_id
                         AND attempt.status = 'accepted'
                  )
              ) OR (
                  case_resolution_code = 'observed_exact_transaction' AND EXISTS (
                      SELECT 1
                        FROM public.evm_sweep_broadcast_attempts AS attempt
                       WHERE attempt.reconciliation_case_id = case_id
                         AND attempt.status = 'accepted'
                  )
              ) THEN
            RAISE EXCEPTION 'resolved EVM sweep broadcast state does not match its exact attempt evidence'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status IN ('settled','reorg_pending') AND
          allocation_status = 'confirmed' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_transaction_links AS link
             WHERE link.evm_sweep_leg_execution_id = checked_execution_id
               AND link.signed_transaction_intent_id = intent_id
        ) THEN
            RAISE EXCEPTION 'settled EVM sweep execution requires its canonical transaction link'
                USING ERRCODE = '23514';
        END IF;
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'settled EVM sweep execution cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
        -- The transaction reached the chain either through an accepted send or
        -- through a reconciliation that observed the exact persisted bytes.
        IF NOT EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'accepted'
        ) AND COALESCE(case_status, '') <> 'resolved' THEN
            RAISE EXCEPTION 'settled EVM sweep execution requires accepted or resolved send evidence'
                USING ERRCODE = '23514';
        END IF;
        -- Settlement and its reorg overlay are one fact, not two: a leg is
        -- settled only while no case disputes it, and reorg_pending only while
        -- one does.
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_canonical_reorg_cases AS reorg
             WHERE reorg.evm_sweep_leg_execution_id = checked_execution_id
               AND reorg.status <> 'resolved'
        ) INTO has_unresolved_reorg_case;
        IF execution_status = 'reorg_pending' AND NOT has_unresolved_reorg_case THEN
            RAISE EXCEPTION 'reorg_pending EVM sweep execution requires an unresolved canonical reorg case'
                USING ERRCODE = '23514';
        END IF;
        IF execution_status = 'settled' AND has_unresolved_reorg_case THEN
            RAISE EXCEPTION 'settled EVM sweep execution cannot carry an unresolved canonical reorg case'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'reconciliation_required' AND
          allocation_status = 'reconciliation_required' THEN
        IF initial_attempt_status NOT IN ('rejected','ambiguous') OR
           case_id IS NULL OR
           case_status NOT IN (
               'pending','running','retry','operator_attention'
           ) OR EXISTS (
               SELECT 1
                 FROM public.evm_sweep_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id = intent_id
                  AND attempt.status = 'accepted'
           ) OR EXISTS (
               SELECT 1
                 FROM public.evm_sweep_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id = intent_id
                  AND attempt.status = 'started'
                  AND NOT (
                      case_status = 'running' AND
                      attempt.reconciliation_case_id = case_id AND
                      attempt.reconciliation_fencing_token = case_fence
                  )
           ) THEN
            RAISE EXCEPTION 'EVM sweep reconciliation state does not match its terminal/root and current-fence evidence'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'operator_attention' THEN
        -- Parking is the state whose whole purpose is that a human decides what
        -- happened, so the schema deliberately does not constrain why the
        -- allocation sits where it does. What must still hold is that nothing is
        -- in flight: a started attempt on a parked execution would be a send
        -- that no worker owns.
        --
        -- Before this branch existed, every terminal-park arm the leg guard
        -- allowed — from signing, broadcast, reconciliation_required, and now
        -- reorg_pending — was unreachable for any execution that had reached a
        -- signed intent, because such a pairing fell through to the split-state
        -- exception below.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'EVM sweep execution parked for an operator cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
    ELSIF execution_status = 'expired_unsent' AND
          allocation_status = 'expired_unsent' THEN
        -- The leg guard already proved the expiration passed with the bytes
        -- off-chain. What this barrier adds is that the evidence trail is
        -- consistent at commit: nothing in flight, and no settlement claim.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'an expired-unsent sweep execution cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_transaction_links AS link
             WHERE link.evm_sweep_leg_execution_id = checked_execution_id
        ) THEN
            RAISE EXCEPTION 'an expired-unsent sweep execution cannot carry a canonical transaction link'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'EVM sweep execution, nonce allocation, attempt, and reconciliation states are split'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

CREATE OR REPLACE FUNCTION public.assert_evm_sweep_execution_parent_consistency(
    checked_session_id UUID
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF checked_session_id IS NULL THEN
        RAISE EXCEPTION 'EVM sweep execution consistency requires a session'
            USING ERRCODE = '23503';
    END IF;
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_leg_executions AS execution
          JOIN public.evm_sweep_items AS item
            ON item.id = execution.evm_sweep_item_id
           AND item.session_id = execution.session_id
          JOIN public.evm_sweep_sessions AS session
            ON session.id = execution.session_id
          JOIN public.evm_sweep_fee_reservations AS reservation
            ON reservation.id = execution.fee_reservation_id
           AND reservation.evm_sweep_item_id = execution.evm_sweep_item_id
         WHERE execution.session_id = checked_session_id
           AND (
               (
                   execution.status = 'cancelled' AND NOT (
                       session.status = 'cancelled' AND
                       item.status = 'cancelled' AND
                       reservation.status = 'released'
                   )
               ) OR (
                   -- Two legs share one hold, so the first to settle leaves it
                   -- active: it is still paying for the second. Which of the
                   -- two states is correct is decided below, by counting the
                   -- fees actually charged against it.
                   execution.status IN ('settled','reorg_pending') AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status IN ('active','consumed')
                   )
               ) OR (
                   -- A parked execution keeps whichever hold state it held when
                   -- it parked: consumed if it had already settled, active if it
                   -- never got that far. Which one is not the schema's business
                   -- once a human owns the row, but it must still be one of them.
                   execution.status = 'operator_attention' AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status IN ('active','consumed')
                   )
               ) OR (
                   -- An expiration that passed with the bytes off-chain
                   -- means the fee was never spent, so the hold must go
                   -- back to the project. The item leaves the active lane
                   -- as skipped: a later session re-observes the balance
                   -- and plans afresh, which is why this is not a retry of
                   -- the same plan at a second signing generation.
                   execution.status = 'expired_unsent' AND NOT (
                       session.status = 'planned' AND
                       item.status = 'skipped' AND
                       reservation.status = 'released' AND
                       reservation.release_reason_code = 'expired_without_inclusion'
                   )
               ) OR (
                   execution.status NOT IN (
                       'cancelled','settled','reorg_pending','operator_attention',
                       'expired_unsent'
                   ) AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'active'
                   )
               ) OR (
                   -- `nonce IS NOT NULL` rather than mere existence: a
                   -- Tron allocation exists to hold the address lane and
                   -- burns no replay slot, so a leg that failed before it
                   -- ever signed is not evidence of a spendable nonce.
                   execution.status = 'failed' AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                          AND allocation.nonce IS NOT NULL
                   )
               ) OR (
                   -- A nonce-bearing execution must never lose its hold. The
                   -- accepted set is active-or-consumed rather than active alone
                   -- so a settled leg that later parked still satisfies it; the
                   -- arms above already pin the exact hold for every status that
                   -- is not parked.
                   execution.status NOT IN (
                       'settled','reorg_pending','expired_unsent'
                   ) AND
                   (session.status <> 'planned' OR
                    item.status <> 'reserved' OR
                    reservation.status NOT IN ('active','consumed')) AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                          AND allocation.nonce IS NOT NULL
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep execution, parent, and fee-hold lifecycle must change atomically before signing'
            USING ERRCODE = '23514';
    END IF;

    -- A hold is consumed exactly when every leg its plan called for has charged
    -- its fee. Both directions matter: consuming early would release money the
    -- remaining leg still has to spend, and leaving it active once every leg
    -- has paid would hold the project's balance down forever.
    --
    -- The count is over fee settlements, not over legs currently in 'settled'.
    -- A settlement record is immutable evidence that money actually left; a
    -- leg's status is not, because a reorg moves a settled leg back out. Keying
    -- on the mutable one would demand that a consumed hold un-consume itself,
    -- which terminal-immutability forbids and which would be wrong anyway —
    -- the fee was really paid.
    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.session_id = checked_session_id
           AND reservation.status IN ('active','consumed')
           AND (
               reservation.status = 'consumed'
           ) IS DISTINCT FROM (
               (
                   SELECT count(*)
                     FROM public.evm_sweep_fee_settlements AS settlement
                    WHERE settlement.fee_reservation_id = reservation.id
               ) = (
                   CASE
                       WHEN reservation.native_plan_id IS NOT NULL THEN 1
                       ELSE (
                           SELECT count(*)
                             FROM public.evm_sweep_erc20_plan_legs AS leg
                            WHERE leg.erc20_plan_id = reservation.erc20_plan_id
                              AND leg.blockchain_id = reservation.blockchain_id
                       )
                   END
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee hold is consumed exactly when every planned leg has charged its fee'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

CREATE OR REPLACE FUNCTION public.assert_evm_sweep_reservation_consistency(
    checked_session_id UUID
)
RETURNS void
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
DECLARE
    session_status TEXT;
    session_cancelled_by TEXT;
    session_cancelled_at TIMESTAMPTZ;
BEGIN
    SELECT session.status, session.cancelled_by, session.cancelled_at
      INTO session_status, session_cancelled_by, session_cancelled_at
      FROM public.evm_sweep_sessions AS session
     WHERE session.id = checked_session_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep reservation session is missing'
            USING ERRCODE = '23503';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_items AS item
         WHERE item.session_id = checked_session_id
           AND (item.status = 'reserved') IS DISTINCT FROM EXISTS (
               SELECT 1
                 FROM public.evm_sweep_fee_reservations AS reservation
                WHERE reservation.evm_sweep_item_id = item.id
                  AND reservation.status IN ('active','consumed')
           )
    ) THEN
        RAISE EXCEPTION 'reserved EVM sweep item and active fee hold must exist together'
            USING ERRCODE = '23514';
    END IF;

    IF session_status = 'cancelled' AND (
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_items AS item
             WHERE item.session_id = checked_session_id
               AND item.status NOT IN ('skipped','cancelled')
        ) OR EXISTS (
            SELECT 1
              FROM public.evm_sweep_fee_reservations AS reservation
              JOIN public.evm_sweep_items AS item
                ON item.id = reservation.evm_sweep_item_id
             WHERE item.session_id = checked_session_id
               AND reservation.status = 'active'
        )
    ) THEN
        RAISE EXCEPTION 'cancelled EVM sweep session must release holds and terminalize items atomically'
            USING ERRCODE = '23514';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.session_id = checked_session_id
           AND (
               (reservation.status IN ('active','consumed') AND (
                    item.status <> 'reserved' OR session_status <> 'planned'
               )) OR
               (reservation.status = 'released' AND
                reservation.release_reason_code = 'session_cancelled' AND (
                    item.status <> 'cancelled' OR session_status <> 'cancelled' OR
                    reservation.released_by IS DISTINCT FROM session_cancelled_by OR
                    reservation.terminal_at > session_cancelled_at
               )) OR
               -- A hold released because the signed bytes expired unsent
               -- belongs to a session that is still planned and to an item
               -- that left the lane. It has no cancellation to agree with,
               -- so it is checked against its own evidence instead.
               (reservation.status = 'released' AND
                reservation.release_reason_code = 'expired_without_inclusion' AND (
                    item.status <> 'skipped' OR session_status <> 'planned' OR NOT EXISTS (
                        SELECT 1
                          FROM public.evm_sweep_leg_executions AS execution
                         WHERE execution.fee_reservation_id = reservation.id
                           AND execution.status = 'expired_unsent'
                    )
               ))
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee hold lifecycle conflicts with item/session evidence'
            USING ERRCODE = '23514';
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_fee_reservations AS reservation
          JOIN public.evm_sweep_items AS item
            ON item.id = reservation.evm_sweep_item_id
         WHERE item.session_id = checked_session_id
           AND NOT (
               (
                   reservation.native_plan_id IS NOT NULL AND
                   reservation.erc20_plan_id IS NULL AND
                   EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_native_plans AS plan
                         JOIN public.chain_assets AS asset
                           ON asset.id = plan.chain_asset_id
                          AND asset.blockchain_id = plan.blockchain_id
                        WHERE plan.id = reservation.native_plan_id
                          AND plan.evm_sweep_item_id = reservation.evm_sweep_item_id
                          AND plan.blockchain_id = reservation.blockchain_id
                          AND plan.chain_asset_id = reservation.native_chain_asset_id
                          AND plan.plan_generation = reservation.plan_generation
                          AND plan.outcome = 'native_transfer'
                          AND asset.standard = 'native'
                          AND asset.amount_model = 'atomic_integer'
                          AND reservation.amount *
                              power(10::numeric, asset.decimals) =
                              plan.maximum_fee_atomic
                          AND NOT EXISTS (
                              SELECT 1
                                FROM public.evm_sweep_native_plans AS newer
                               WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                                 AND newer.plan_generation > plan.plan_generation
                          )
                   )
               ) OR (
                   reservation.native_plan_id IS NULL AND
                   reservation.erc20_plan_id IS NOT NULL AND
                   EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_erc20_plans AS plan
                         JOIN public.chain_assets AS asset
                           ON asset.id = plan.native_chain_asset_id
                          AND asset.blockchain_id = plan.blockchain_id
                        WHERE plan.id = reservation.erc20_plan_id
                          AND plan.evm_sweep_item_id = reservation.evm_sweep_item_id
                          AND plan.blockchain_id = reservation.blockchain_id
                          AND plan.native_chain_asset_id = reservation.native_chain_asset_id
                          AND plan.plan_generation = reservation.plan_generation
                          AND plan.outcome = 'token_transfer'
                          AND asset.standard = 'native'
                          AND asset.amount_model = 'atomic_integer'
                          AND reservation.amount *
                              power(10::numeric, asset.decimals) =
                              plan.aggregate_maximum_fee_atomic
                          AND NOT EXISTS (
                              SELECT 1
                                FROM public.evm_sweep_erc20_plans AS newer
                               WHERE newer.evm_sweep_item_id = plan.evm_sweep_item_id
                                 AND newer.plan_generation > plan.plan_generation
                          )
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep fee reservation no longer matches its exact greatest plan'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

COMMIT;
