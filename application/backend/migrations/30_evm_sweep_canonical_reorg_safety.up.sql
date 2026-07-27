BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 30 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 30 — canonical reorg safety for EVM sweeps.
--
-- Migration 28 gave a sweep leg a terminal `settled` state proven by a link to
-- a canonical transaction. A canonical reorg can take that transaction away
-- again. The money side is already handled: sweep postings are chain-effect
-- derived, so the existing append-only reversal in ReverseReorgTx unwinds them
-- exactly. What has no owner is the sweep *state machine* — a leg would stay
-- `settled`, its fee hold `consumed`, and its nonce `confirmed`, describing a
-- transaction that is no longer on chain.
--
-- This migration adds the durable overlay that keeps such a leg fenced until
-- the exact same signed transaction reappears:
--
--   settled --(orphaned)--> reorg_pending --(same hash reappears)--> settled
--                                         \--(anything else)--> operator_attention
--
-- Nothing terminal is rewritten. The signed intent, the nonce allocation, the
-- fee reservation and every posting remain immutable evidence; only the leg's
-- own status, the frozen state of the affected accounts, and this case's own
-- rows change. A leg that reaches operator_attention stays fenced: the accounts
-- remain frozen until a human resolves it.
--
-- Like migrations 18-29 this adds storage and guards only. Sweeping remains
-- unreachable until its startup gate is lifted.

-- ---------------------------------------------------------------------------
-- (a) A settled leg gains exactly one non-terminal successor.
-- ---------------------------------------------------------------------------
ALTER TABLE public.evm_sweep_leg_executions
    DROP CONSTRAINT ck_evm_sweep_leg_executions_status,
    ADD CONSTRAINT ck_evm_sweep_leg_executions_status CHECK (status IN (
        'queued','signing','broadcast','reconciliation_required',
        'settled','reorg_pending','failed','operator_attention','cancelled'
    ));

-- ---------------------------------------------------------------------------
-- (b) The durable overlay for one orphaned sweep transaction.
-- ---------------------------------------------------------------------------
CREATE TABLE public.evm_sweep_canonical_reorg_cases (
    id UUID PRIMARY KEY,
    evm_sweep_leg_execution_id UUID NOT NULL,
    project_id UUID NOT NULL REFERENCES public.projects(id) ON DELETE RESTRICT,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,
    chain_asset_id UUID NOT NULL,
    chain_transaction_id UUID NOT NULL,
    signed_transaction_intent_id UUID NOT NULL,
    transaction_link_id UUID NOT NULL,
    fee_reservation_id UUID NOT NULL,
    -- Generation numbering makes a second reorg of the same leg a new case
    -- rather than a rewrite of the first one's evidence.
    generation BIGINT NOT NULL CHECK (generation > 0),
    status VARCHAR(32) NOT NULL DEFAULT 'open' CHECK (status IN (
        'open', 'reappeared', 'operator_attention', 'resolved'
    )),
    tx_hash TEXT NOT NULL CHECK (tx_hash ~ '^0x[0-9a-f]{64}$'),
    source_address TEXT NOT NULL CHECK (source_address ~ '^0x[0-9a-f]{40}$'),
    destination_address TEXT NOT NULL CHECK (
        destination_address ~ '^0x[0-9a-f]{40}$' AND
        destination_address <> source_address
    ),
    former_execution_status VARCHAR(32) NOT NULL
        CHECK (former_execution_status = 'settled'),
    former_transaction_state VARCHAR(16) NOT NULL CHECK (
        former_transaction_state IN ('detected', 'confirming', 'confirmed')
    ),
    former_inclusion_block_id UUID NOT NULL,
    former_inclusion_position BIGINT NOT NULL CHECK (former_inclusion_position >= 0),
    former_inclusion_block_hash TEXT NOT NULL
        CHECK (btrim(former_inclusion_block_hash) <> ''),
    reason_code VARCHAR(100) NOT NULL DEFAULT 'canonical_chain_reorg'
        CHECK (reason_code = 'canonical_chain_reorg'),
    -- Set only when the case parks for a human; the code names what diverged.
    attention_reason_code VARCHAR(100) CHECK (
        attention_reason_code IS NULL OR
        attention_reason_code ~ '^[a-z][a-z0-9_]{0,99}$'
    ),
    audit_event_id UUID REFERENCES public.audit_events(id) ON DELETE RESTRICT,
    detected_by VARCHAR(255) NOT NULL CHECK (btrim(detected_by) <> ''),
    detected_at TIMESTAMPTZ(6) NOT NULL,
    reappeared_at TIMESTAMPTZ(6),
    operator_attention_at TIMESTAMPTZ(6),
    resolved_at TIMESTAMPTZ(6),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    CONSTRAINT uq_evm_sweep_canonical_reorg_case_generation
        UNIQUE (evm_sweep_leg_execution_id, generation),
    CONSTRAINT uq_evm_sweep_canonical_reorg_case_scope
        UNIQUE (id, project_id, blockchain_id),
    CONSTRAINT fk_evm_sweep_canonical_reorg_case_execution
        FOREIGN KEY (evm_sweep_leg_execution_id, project_id, blockchain_id)
        REFERENCES public.evm_sweep_leg_executions(id, project_id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_canonical_reorg_case_intent
        FOREIGN KEY (
            signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id
        )
        REFERENCES public.evm_sweep_signed_transaction_intents(
            id, evm_sweep_leg_execution_id, blockchain_id
        )
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_canonical_reorg_case_transaction
        FOREIGN KEY (chain_transaction_id, blockchain_id)
        REFERENCES public.chain_transactions(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_canonical_reorg_case_former_block
        FOREIGN KEY (former_inclusion_block_id, blockchain_id)
        REFERENCES public.chain_blocks(id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT ck_evm_sweep_canonical_reorg_case_lifecycle CHECK (
        (
            status = 'open' AND reappeared_at IS NULL AND
            operator_attention_at IS NULL AND resolved_at IS NULL AND
            attention_reason_code IS NULL
        ) OR (
            status = 'reappeared' AND reappeared_at IS NOT NULL AND
            operator_attention_at IS NULL AND resolved_at IS NULL AND
            attention_reason_code IS NULL
        ) OR (
            status = 'operator_attention' AND operator_attention_at IS NOT NULL AND
            resolved_at IS NULL AND attention_reason_code IS NOT NULL
        ) OR (
            status = 'resolved' AND resolved_at IS NOT NULL AND
            reappeared_at IS NOT NULL AND operator_attention_at IS NULL AND
            attention_reason_code IS NULL
        )
    ),
    CHECK (detected_at >= created_at - INTERVAL '10 minutes'),
    CHECK (reappeared_at IS NULL OR reappeared_at >= detected_at),
    CHECK (operator_attention_at IS NULL OR operator_attention_at >= detected_at),
    CHECK (resolved_at IS NULL OR resolved_at >= detected_at),
    CHECK (resolved_at IS NULL OR reappeared_at IS NULL OR resolved_at >= reappeared_at),
    CHECK (updated_at >= created_at)
);

-- One unresolved case per leg: a second reorg cannot open while the first is
-- still fencing the same accounts.
CREATE UNIQUE INDEX uq_evm_sweep_canonical_reorg_case_current
    ON public.evm_sweep_canonical_reorg_cases (evm_sweep_leg_execution_id)
    WHERE status <> 'resolved';
CREATE INDEX idx_evm_sweep_canonical_reorg_cases_open
    ON public.evm_sweep_canonical_reorg_cases (status, detected_at, id)
    WHERE status <> 'resolved';
CREATE INDEX idx_evm_sweep_canonical_reorg_cases_transaction
    ON public.evm_sweep_canonical_reorg_cases (chain_transaction_id, generation);

CREATE FUNCTION public.validate_new_evm_sweep_canonical_reorg_case()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    execution_status TEXT;
    execution_source TEXT;
    execution_destination TEXT;
    execution_fee_reservation UUID;
    execution_asset UUID;
    link_transaction UUID;
    link_intent UUID;
    link_hash TEXT;
    transaction_state TEXT;
    transaction_hash TEXT;
    block_position BIGINT;
    block_hash TEXT;
    expected_generation BIGINT;
    audit_project UUID;
BEGIN
    IF NEW.status <> 'open' OR NEW.reappeared_at IS NOT NULL OR
       NEW.operator_attention_at IS NOT NULL OR NEW.resolved_at IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep canonical reorg case must start open'
            USING ERRCODE = '23514';
    END IF;

    -- The case is opened while the leg is still settled; the caller flips it to
    -- reorg_pending afterwards, inside the same transaction.
    SELECT execution.status, execution.source_address, execution.destination_address,
           execution.fee_reservation_id, execution.chain_asset_id
      INTO execution_status, execution_source, execution_destination,
           execution_fee_reservation, execution_asset
      FROM public.evm_sweep_leg_executions AS execution
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.project_id = NEW.project_id
       AND execution.blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR execution_status <> 'settled' THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case requires a settled leg execution'
            USING ERRCODE = '23514';
    END IF;
    IF execution_source IS DISTINCT FROM NEW.source_address OR
       execution_destination IS DISTINCT FROM NEW.destination_address OR
       execution_fee_reservation IS DISTINCT FROM NEW.fee_reservation_id OR
       execution_asset IS DISTINCT FROM NEW.chain_asset_id THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case must describe its own execution'
            USING ERRCODE = '23514';
    END IF;

    -- The orphaned transaction must be the exact one that settled this leg.
    SELECT link.chain_transaction_id, link.signed_transaction_intent_id, link.tx_hash
      INTO link_transaction, link_intent, link_hash
      FROM public.evm_sweep_transaction_links AS link
     WHERE link.id = NEW.transaction_link_id
       AND link.evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id
       AND link.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR
       link_transaction IS DISTINCT FROM NEW.chain_transaction_id OR
       link_intent IS DISTINCT FROM NEW.signed_transaction_intent_id OR
       link_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case must cite its own settlement link'
            USING ERRCODE = '23514';
    END IF;

    SELECT transaction.state, transaction.tx_hash
      INTO transaction_state, transaction_hash
      FROM public.chain_transactions AS transaction
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id
     FOR SHARE;
    IF NOT FOUND OR transaction_state <> 'reverted' OR
       transaction_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case requires its reverted canonical transaction'
            USING ERRCODE = '23514';
    END IF;

    -- Former inclusion is copied evidence, not a claim: it must match the block
    -- the transaction actually occupied.
    SELECT block.position, block.block_hash
      INTO block_position, block_hash
      FROM public.chain_blocks AS block
     WHERE block.id = NEW.former_inclusion_block_id
       AND block.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR block_hash IS DISTINCT FROM NEW.former_inclusion_block_hash THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case former inclusion block does not match'
            USING ERRCODE = '23514';
    END IF;

    SELECT coalesce(max(existing.generation), 0) + 1
      INTO expected_generation
      FROM public.evm_sweep_canonical_reorg_cases AS existing
     WHERE existing.evm_sweep_leg_execution_id = NEW.evm_sweep_leg_execution_id;
    IF NEW.generation <> expected_generation THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg generation must be % , got %',
            expected_generation, NEW.generation
            USING ERRCODE = '23514';
    END IF;

    IF NEW.audit_event_id IS NOT NULL THEN
        SELECT event.project_id INTO audit_project
          FROM public.audit_events AS event WHERE event.id = NEW.audit_event_id;
        IF NOT FOUND OR audit_project IS DISTINCT FROM NEW.project_id THEN
            RAISE EXCEPTION 'EVM sweep canonical reorg audit event must belong to the case project'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_canonical_reorg_cases_insert_guard
BEFORE INSERT ON public.evm_sweep_canonical_reorg_cases
FOR EACH ROW EXECUTE FUNCTION public.validate_new_evm_sweep_canonical_reorg_case();

CREATE FUNCTION public.protect_evm_sweep_canonical_reorg_case()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.chain_transaction_id IS DISTINCT FROM OLD.chain_transaction_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.transaction_link_id IS DISTINCT FROM OLD.transaction_link_id OR
       NEW.fee_reservation_id IS DISTINCT FROM OLD.fee_reservation_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.former_execution_status IS DISTINCT FROM OLD.former_execution_status OR
       NEW.former_transaction_state IS DISTINCT FROM OLD.former_transaction_state OR
       NEW.former_inclusion_block_id IS DISTINCT FROM OLD.former_inclusion_block_id OR
       NEW.former_inclusion_position IS DISTINCT FROM OLD.former_inclusion_position OR
       NEW.former_inclusion_block_hash IS DISTINCT FROM OLD.former_inclusion_block_hash OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.audit_event_id IS DISTINCT FROM OLD.audit_event_id OR
       NEW.detected_by IS DISTINCT FROM OLD.detected_by OR
       NEW.detected_at IS DISTINCT FROM OLD.detected_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case evidence is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'resolved' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'resolved EVM sweep canonical reorg cases are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    -- operator_attention is deliberately absorbing: only a human, through a
    -- separate reviewed change, ever moves a case out of it.
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'open' AND NEW.status IN ('reappeared', 'operator_attention')) OR
        (OLD.status = 'reappeared' AND NEW.status IN ('resolved', 'operator_attention'))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep canonical reorg case transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_canonical_reorg_cases_identity_guard
BEFORE UPDATE OR DELETE ON public.evm_sweep_canonical_reorg_cases
FOR EACH ROW EXECUTE FUNCTION public.protect_evm_sweep_canonical_reorg_case();

-- ---------------------------------------------------------------------------
-- (c) Account fences. A sweep moves value between two addresses of the same
-- project asset account, and pays a native fee; on a native sweep both are the
-- same account, so purpose is part of the key exactly as it is for withdrawals.
-- ---------------------------------------------------------------------------
CREATE TABLE public.evm_sweep_canonical_reorg_account_fences (
    case_id UUID NOT NULL,
    project_asset_account_id UUID NOT NULL,
    project_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    chain_asset_id UUID NOT NULL,
    purpose VARCHAR(16) NOT NULL CHECK (purpose IN ('principal', 'network_fee')),
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (case_id, project_asset_account_id, purpose),
    CONSTRAINT uq_evm_sweep_canonical_reorg_account_fence_purpose
        UNIQUE (case_id, purpose),
    CONSTRAINT fk_evm_sweep_canonical_reorg_account_fence_case
        FOREIGN KEY (case_id, project_id, blockchain_id)
        REFERENCES public.evm_sweep_canonical_reorg_cases(id, project_id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_canonical_reorg_account_fence_account
        FOREIGN KEY (project_asset_account_id, project_id, blockchain_id, chain_asset_id)
        REFERENCES public.project_asset_accounts(
            id, project_id, blockchain_id, chain_asset_id
        )
        ON DELETE RESTRICT
);

CREATE INDEX idx_evm_sweep_canonical_reorg_account_fences_owner
    ON public.evm_sweep_canonical_reorg_account_fences (
        project_asset_account_id, case_id, purpose
    );

CREATE FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    case_status TEXT;
    case_asset UUID;
    account_status TEXT;
    account_reason TEXT;
BEGIN
    SELECT reorg.status, reorg.chain_asset_id
      INTO case_status, case_asset
      FROM public.evm_sweep_canonical_reorg_cases AS reorg
     WHERE reorg.id = NEW.case_id
       AND reorg.project_id = NEW.project_id
       AND reorg.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'EVM sweep reorg account fence requires an unresolved case'
            USING ERRCODE = '23514';
    END IF;
    -- The principal fence is the swept asset's account. The fee fence is the
    -- native asset's account, which on a token sweep is a different account.
    IF NEW.purpose = 'principal' AND NEW.chain_asset_id IS DISTINCT FROM case_asset THEN
        RAISE EXCEPTION 'EVM sweep reorg principal fence must hold the swept asset account'
            USING ERRCODE = '23514';
    END IF;

    SELECT account.status, account.status_reason_code
      INTO account_status, account_reason
      FROM public.project_asset_accounts AS account
     WHERE account.id = NEW.project_asset_account_id
       AND account.project_id = NEW.project_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'frozen' OR
       account_reason IS DISTINCT FROM 'evm_sweep_canonical_reorg' THEN
        RAISE EXCEPTION 'EVM sweep reorg account fence requires its matching fail-closed frozen account'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_canonical_reorg_account_fences_insert_guard
BEFORE INSERT ON public.evm_sweep_canonical_reorg_account_fences
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence();

CREATE FUNCTION public.reject_evm_sweep_canonical_reorg_account_fence_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog
AS $$
BEGIN
    RAISE EXCEPTION 'EVM sweep canonical reorg account fences are append-only'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER evm_sweep_canonical_reorg_account_fences_immutable
BEFORE UPDATE OR DELETE ON public.evm_sweep_canonical_reorg_account_fences
FOR EACH ROW
EXECUTE FUNCTION public.reject_evm_sweep_canonical_reorg_account_fence_mutation();

-- ---------------------------------------------------------------------------
-- (d) Commit-time barrier. An unresolved case must own a fence for every
-- account it froze, and every account it fences must actually be frozen for
-- this reason. Deferred so one transaction may open the case, freeze the
-- accounts and record the fences in any order.
-- ---------------------------------------------------------------------------
CREATE FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    fenced_purposes INTEGER;
BEGIN
    IF NEW.status <> 'resolved' THEN
        -- The principal fence is mandatory; the fee fence is a second row only
        -- when the fee account differs, so at least one must exist and the
        -- principal one must be present.
        SELECT count(*) INTO fenced_purposes
          FROM public.evm_sweep_canonical_reorg_account_fences AS fence
         WHERE fence.case_id = NEW.id AND fence.purpose = 'principal';
        IF fenced_purposes <> 1 THEN
            RAISE EXCEPTION 'unresolved EVM sweep canonical reorg case must fence its principal account'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM public.evm_sweep_canonical_reorg_account_fences AS fence
          JOIN public.project_asset_accounts AS account
            ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND EXISTS (
               SELECT 1
                 FROM public.evm_sweep_canonical_reorg_cases AS owner
                 JOIN public.evm_sweep_canonical_reorg_account_fences AS owner_fence
                   ON owner_fence.case_id = owner.id
                WHERE owner_fence.project_asset_account_id = fence.project_asset_account_id
                  AND owner.status <> 'resolved'
           )
           AND (
               account.status <> 'frozen' OR
               account.status_reason_code IS DISTINCT FROM 'evm_sweep_canonical_reorg'
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case account ownership and frozen state diverged'
            USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$$;

CREATE CONSTRAINT TRIGGER evm_sweep_canonical_reorg_cases_fence_guard
AFTER INSERT OR UPDATE ON public.evm_sweep_canonical_reorg_cases
DEFERRABLE INITIALLY DEFERRED
FOR EACH ROW EXECUTE FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences();

-- ---------------------------------------------------------------------------
-- (e) The leg execution guard learns the reorg arc.
--
-- Replaces migration 28's function, changing only what `settled` may do and
-- adding the two reorg_pending transitions. Every other rule is carried over
-- unchanged and byte-identically.
-- ---------------------------------------------------------------------------
CREATE OR REPLACE FUNCTION public.protect_evm_sweep_leg_execution()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    has_nonce_allocation BOOLEAN;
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
    IF OLD.status IN ('failed','operator_attention','cancelled') AND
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
    ) INTO has_nonce_allocation;
    IF has_nonce_allocation AND OLD.status = 'signing' AND (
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
        RAISE EXCEPTION 'nonce-bearing EVM sweep execution cannot be reclaimed, failed, or cancelled'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND
         NEW.status IN ('signing','failed','cancelled')) OR
        (OLD.status = 'signing' AND
         NEW.status IN (
             'broadcast','reconciliation_required','failed',
             'operator_attention','cancelled'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN ('settled','reconciliation_required','operator_attention')) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN ('broadcast','operator_attention')) OR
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
            ELSIF NOT has_nonce_allocation AND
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

-- ---------------------------------------------------------------------------
-- (f) The two commit-time barriers learn reorg_pending.
--
-- Both are migration 28's functions with the smallest possible change: a
-- reorg_pending leg keeps exactly the settled shape (confirmed allocation,
-- canonical link, consumed hold, no started attempt), and the settled/pending
-- distinction is tied to whether an unresolved case exists.
-- ---------------------------------------------------------------------------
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
    ELSE
        RAISE EXCEPTION 'EVM sweep execution, nonce allocation, attempt, and reconciliation states are split'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

-- A reorg_pending leg keeps the settled parent and consumed-hold pairing.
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
                   execution.status IN ('settled','reorg_pending') AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'consumed'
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
                   execution.status NOT IN (
                       'cancelled','settled','reorg_pending','operator_attention'
                   ) AND NOT (
                       session.status = 'planned' AND
                       item.status = 'reserved' AND
                       reservation.status = 'active'
                   )
               ) OR (
                   execution.status = 'failed' AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                   )
               ) OR (
                   -- A nonce-bearing execution must never lose its hold. The
                   -- accepted set is active-or-consumed rather than active alone
                   -- so a settled leg that later parked still satisfies it; the
                   -- arms above already pin the exact hold for every status that
                   -- is not parked.
                   execution.status NOT IN ('settled','reorg_pending') AND
                   (session.status <> 'planned' OR
                    item.status <> 'reserved' OR
                    reservation.status NOT IN ('active','consumed')) AND EXISTS (
                       SELECT 1
                         FROM public.evm_sweep_nonce_allocations AS allocation
                        WHERE allocation.evm_sweep_leg_execution_id = execution.id
                   )
               )
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep execution, parent, and fee-hold lifecycle must change atomically before signing'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

GRANT SELECT, INSERT, UPDATE ON TABLE
    public.evm_sweep_canonical_reorg_cases
TO fiatless_runtime;
GRANT SELECT, INSERT ON TABLE
    public.evm_sweep_canonical_reorg_account_fences
TO fiatless_runtime;
GRANT SELECT ON TABLE
    public.evm_sweep_canonical_reorg_cases,
    public.evm_sweep_canonical_reorg_account_fences
TO fiatless_sweep_writer;

COMMENT ON TABLE public.evm_sweep_canonical_reorg_cases IS
    'Durable fail-closed overlay for a settled EVM sweep leg orphaned by a canonical reorg.';
COMMENT ON TABLE public.evm_sweep_canonical_reorg_account_fences IS
    'Append-only ownership of frozen project asset accounts by unresolved EVM sweep reorg cases.';

COMMIT;
