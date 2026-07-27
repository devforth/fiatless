BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 33 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Migration 33 — the ERC-20 gas top-up leg becomes executable.
--
-- Planning has always been able to produce a two-leg ERC-20 sweep: when the
-- deposit wallet cannot pay for its own token transfer, leg 0 tops it up from
-- the treasury and leg 1 moves the token. Execution has never been able to run
-- one. `ClaimPreparation` refuses a two-leg plan outright, so the sweep silently
-- never happens while its fee hold stays active forever.
--
-- Three things in the shipped schema stand in the way, and each is a real
-- safety rule that has to be re-expressed rather than removed.
--
-- 1. `kind` admits only 'native_transfer' and 'token_transfer'. The top-up is
--    neither: it is an ERC-20 plan's leg, but it moves native value.
--
-- 2. `fk_evm_sweep_leg_executions_erc20_plan` pins every ERC-20 execution to
--    (source = plan.source_address, destination = plan.treasury_address). The
--    top-up runs in exactly the opposite direction — treasury pays the deposit
--    wallet — so under that FK it is unrepresentable. An FK cannot branch on a
--    column, so the pairing moves into the insert guard, which can.
--
-- 3. Nothing orders the two legs. Signing the token transfer before the top-up
--    has landed would send a transaction the source cannot pay for: it reverts,
--    the fee is spent, and the sweep still has not happened. The guard now
--    requires the top-up to be *settled* — confirmed and posted — before the
--    token leg may even be created.
--
-- The fee hold has to change with them. Migration 28 modelled it as one hold
-- consumed by exactly one fee posting, which is true for a one-leg sweep and
-- false for a two-leg one: the hold covers the aggregate of both legs' fees, so
-- it cannot be consumed when the first leg settles — the second still needs it.
-- The hold now fans out into a per-leg settlement record, and is consumed only
-- once every leg the plan called for has settled.

-- The narrowed foreign key below needs its referenced columns to be provably
-- unique, so this comes first.
ALTER TABLE public.evm_sweep_erc20_plans
    ADD CONSTRAINT uq_evm_sweep_erc20_plans_execution_identity
        UNIQUE (id, evm_sweep_item_id, blockchain_id,
                token_chain_asset_id, plan_generation);

ALTER TABLE public.evm_sweep_leg_executions
    DROP CONSTRAINT evm_sweep_leg_executions_kind_check,
    DROP CONSTRAINT ck_evm_sweep_leg_executions_plan_shape,
    DROP CONSTRAINT fk_evm_sweep_leg_executions_erc20_plan,
    ADD CONSTRAINT ck_evm_sweep_leg_executions_kind CHECK (
        kind IN ('native_transfer','token_transfer','gas_top_up')
    ),
    ADD CONSTRAINT ck_evm_sweep_leg_executions_plan_shape CHECK (
        (
            kind = 'native_transfer' AND
            native_plan_id IS NOT NULL AND
            erc20_plan_id IS NULL AND erc20_plan_leg_id IS NULL
        ) OR (
            kind IN ('token_transfer','gas_top_up') AND
            native_plan_id IS NULL AND
            erc20_plan_id IS NOT NULL AND erc20_plan_leg_id IS NOT NULL
        )
    ),
    -- The narrowed FK keeps every identity column the old one carried except
    -- the two address columns, whose correct pairing now depends on the kind.
    ADD CONSTRAINT fk_evm_sweep_leg_executions_erc20_plan
        FOREIGN KEY (
            erc20_plan_id, evm_sweep_item_id, blockchain_id,
            chain_asset_id, plan_generation
        )
        REFERENCES public.evm_sweep_erc20_plans(
            id, evm_sweep_item_id, blockchain_id,
            token_chain_asset_id, plan_generation
        )
        MATCH SIMPLE ON DELETE RESTRICT;

-- A gas top-up leg execution must name the source wallet it is funding, and
-- that wallet is the plan's source. Recording it anywhere else would send
-- treasury money to an address no plan authorised.
COMMENT ON COLUMN public.evm_sweep_leg_executions.destination_address IS
    'Logical beneficiary: the native recipient, the ERC-20 treasury, or — for a gas top-up — the source wallet being funded. The ERC-20 plan leg retains the transaction-envelope token contract.';

CREATE OR REPLACE FUNCTION public.validate_new_evm_sweep_leg_execution()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    current_session_status TEXT;
    current_item_status TEXT;
    current_reservation_status TEXT;
    current_plan_generation BIGINT;
    current_native_plan_id UUID;
    current_erc20_plan_id UUID;
    plan_source_address TEXT;
    plan_treasury_address TEXT;
    plan_leg_count INTEGER;
    top_up_leg_id UUID;
    settled_top_up_count INTEGER;
BEGIN
    IF NEW.status <> 'queued' OR NEW.max_attempts <> 20 OR
       NEW.lease_owner IS NOT NULL OR NEW.lease_acquired_at IS NOT NULL OR
       NEW.lease_expires_at IS NOT NULL OR NEW.lease_fencing_token <> 0 OR
       NEW.attempt_count <> 0 OR NEW.last_attempt_at IS NOT NULL OR
       NEW.failure_code IS NOT NULL OR NEW.attention_reason_code IS NOT NULL OR
       NEW.attention_requested_at IS NOT NULL OR NEW.cancelled_by IS NOT NULL OR
       NEW.cancel_reason_code IS NOT NULL OR NEW.cancelled_at IS NOT NULL THEN
        RAISE EXCEPTION 'new EVM sweep leg execution must start queued and unowned'
            USING ERRCODE = '23514';
    END IF;

    SELECT session.status, item.status, reservation.status,
           reservation.plan_generation,
           reservation.native_plan_id, reservation.erc20_plan_id
      INTO current_session_status, current_item_status,
           current_reservation_status, current_plan_generation,
           current_native_plan_id, current_erc20_plan_id
      FROM public.evm_sweep_sessions AS session
      JOIN public.evm_sweep_items AS item
        ON item.id = NEW.evm_sweep_item_id
       AND item.session_id = session.id
       AND item.project_id = session.project_id
       AND item.blockchain_id = session.blockchain_id
       AND item.chain_asset_id = session.chain_asset_id
      JOIN public.evm_sweep_fee_reservations AS reservation
        ON reservation.id = NEW.fee_reservation_id
       AND reservation.evm_sweep_item_id = item.id
       AND reservation.project_id = item.project_id
       AND reservation.blockchain_id = item.blockchain_id
     WHERE session.id = NEW.session_id
       AND session.project_id = NEW.project_id
       AND session.blockchain_id = NEW.blockchain_id
       AND session.chain_asset_id = NEW.chain_asset_id
     FOR SHARE OF session, item, reservation;
    IF NOT FOUND OR current_session_status <> 'planned' OR
       current_item_status <> 'reserved' OR
       current_reservation_status <> 'active' OR
       current_plan_generation IS DISTINCT FROM NEW.plan_generation OR NOT (
           (
               NEW.kind = 'native_transfer' AND
               current_native_plan_id IS NOT DISTINCT FROM NEW.native_plan_id AND
               current_erc20_plan_id IS NULL
           ) OR (
               NEW.kind IN ('token_transfer','gas_top_up') AND
               current_native_plan_id IS NULL AND
               current_erc20_plan_id IS NOT DISTINCT FROM NEW.erc20_plan_id
           )
       ) THEN
        RAISE EXCEPTION 'EVM sweep leg execution must match its active exact reserved plan'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.kind IN ('token_transfer','gas_top_up') THEN
        SELECT lower(plan.source_address), lower(plan.treasury_address)
          INTO plan_source_address, plan_treasury_address
          FROM public.evm_sweep_erc20_plans AS plan
         WHERE plan.id = NEW.erc20_plan_id
           AND plan.blockchain_id = NEW.blockchain_id
         FOR SHARE OF plan;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'EVM sweep leg execution references no ERC-20 plan'
                USING ERRCODE = '23503';
        END IF;

        -- The address pairing the dropped foreign key used to enforce, now
        -- branched by kind. A token transfer moves the token from the source
        -- to the treasury; a gas top-up moves native the other way.
        IF NEW.kind = 'token_transfer' AND (
               lower(NEW.source_address) IS DISTINCT FROM plan_source_address OR
               lower(NEW.destination_address) IS DISTINCT FROM plan_treasury_address
           ) THEN
            RAISE EXCEPTION 'EVM sweep token transfer must run from the planned source to the planned treasury'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.kind = 'gas_top_up' AND (
               lower(NEW.source_address) IS DISTINCT FROM plan_treasury_address OR
               lower(NEW.destination_address) IS DISTINCT FROM plan_source_address
           ) THEN
            RAISE EXCEPTION 'EVM sweep gas top-up must run from the planned treasury to the planned source'
                USING ERRCODE = '23514';
        END IF;

        SELECT count(*) INTO plan_leg_count
          FROM public.evm_sweep_erc20_plan_legs AS leg
         WHERE leg.erc20_plan_id = NEW.erc20_plan_id
           AND leg.blockchain_id = NEW.blockchain_id;

        -- A single-leg plan has no top-up, so a top-up execution against it
        -- would be funding nobody's shortfall.
        IF NEW.kind = 'gas_top_up' AND plan_leg_count <> 2 THEN
            RAISE EXCEPTION 'EVM sweep gas top-up requires a two-leg plan'
                USING ERRCODE = '23514';
        END IF;

        -- Ordering. The token transfer spends the gas the top-up delivers, so
        -- it may not be created until that top-up has actually landed and
        -- settled. Anything weaker sends a transaction the source cannot pay
        -- for: it reverts, the fee is spent, and nothing is swept.
        IF NEW.kind = 'token_transfer' AND plan_leg_count = 2 THEN
            SELECT leg.id INTO top_up_leg_id
              FROM public.evm_sweep_erc20_plan_legs AS leg
             WHERE leg.erc20_plan_id = NEW.erc20_plan_id
               AND leg.blockchain_id = NEW.blockchain_id
               AND leg.kind = 'gas_top_up';
            IF top_up_leg_id IS NULL THEN
                RAISE EXCEPTION 'EVM sweep two-leg plan is missing its gas top-up leg'
                    USING ERRCODE = '23514';
            END IF;
            SELECT count(*) INTO settled_top_up_count
              FROM public.evm_sweep_leg_executions AS top_up
             WHERE top_up.erc20_plan_leg_id = top_up_leg_id
               AND top_up.erc20_plan_id = NEW.erc20_plan_id
               AND top_up.blockchain_id = NEW.blockchain_id
               AND top_up.fee_reservation_id = NEW.fee_reservation_id
               AND top_up.status = 'settled';
            IF settled_top_up_count <> 1 THEN
                RAISE EXCEPTION 'EVM sweep token transfer requires its gas top-up to be settled first'
                    USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

-- ── The fee hold fans out over its legs ────────────────────────────────────
--
-- One row per leg that actually paid a network fee, each bound to the exact
-- posting canonical ingestion wrote for it. The hold is consumed against the
-- sum, never against a single posting, so a two-leg sweep cannot overspend its
-- reservation by settling twice.
CREATE TABLE public.evm_sweep_fee_settlements (
    id UUID PRIMARY KEY,
    fee_reservation_id UUID NOT NULL,
    evm_sweep_leg_execution_id UUID NOT NULL,
    project_asset_posting_id UUID NOT NULL,
    project_id UUID NOT NULL,
    blockchain_id UUID NOT NULL,
    -- Unconstrained NUMERIC, exactly like the hold and the posting it mirrors.
    -- A fee is a decimal amount, not an atomic one; a fixed scale here would
    -- silently truncate it to zero and let the hold close having charged
    -- nothing.
    amount NUMERIC NOT NULL CHECK (amount >= 0),
    settled_by VARCHAR(255) NOT NULL CHECK (btrim(settled_by) <> ''),
    settled_at TIMESTAMPTZ(6) NOT NULL,
    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,
    -- A leg pays its fee exactly once, and a posting settles exactly one leg.
    CONSTRAINT uq_evm_sweep_fee_settlements_execution
        UNIQUE (evm_sweep_leg_execution_id),
    CONSTRAINT uq_evm_sweep_fee_settlements_posting
        UNIQUE (project_asset_posting_id),
    CONSTRAINT fk_evm_sweep_fee_settlements_execution
        FOREIGN KEY (evm_sweep_leg_execution_id, project_id, blockchain_id)
        REFERENCES public.evm_sweep_leg_executions(id, project_id, blockchain_id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_fee_settlements_reservation
        FOREIGN KEY (fee_reservation_id)
        REFERENCES public.evm_sweep_fee_reservations(id)
        ON DELETE RESTRICT,
    CONSTRAINT fk_evm_sweep_fee_settlements_posting
        FOREIGN KEY (project_asset_posting_id)
        REFERENCES public.project_asset_postings(id)
        ON DELETE RESTRICT,
    CHECK (settled_at >= created_at - INTERVAL '10 minutes')
);

CREATE INDEX idx_evm_sweep_fee_settlements_reservation
    ON public.evm_sweep_fee_settlements (fee_reservation_id);

-- Fee settlement records are evidence. Once written they never move.
CREATE FUNCTION public.protect_evm_sweep_fee_settlement()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    posting_direction TEXT;
    posting_account UUID;
    posting_asset UUID;
    posting_role TEXT;
    posting_amount NUMERIC;
    hold_account UUID;
    hold_asset UUID;
    hold_amount NUMERIC;
    hold_status TEXT;
    settled_total NUMERIC;
    execution_status TEXT;
BEGIN
    IF TG_OP IN ('UPDATE', 'DELETE') THEN
        RAISE EXCEPTION 'EVM sweep fee settlements are immutable'
            USING ERRCODE = '55000';
    END IF;

    SELECT reservation.project_asset_account_id, reservation.native_chain_asset_id,
           reservation.amount, reservation.status
      INTO hold_account, hold_asset, hold_amount, hold_status
      FROM public.evm_sweep_fee_reservations AS reservation
     WHERE reservation.id = NEW.fee_reservation_id
       AND reservation.project_id = NEW.project_id
       AND reservation.blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'EVM sweep fee settlement references no fee reservation'
            USING ERRCODE = '23503';
    END IF;
    -- A hold that has already gone terminal cannot acquire another leg's fee.
    IF hold_status <> 'active' THEN
        RAISE EXCEPTION 'EVM sweep fee settlement requires an active fee reservation'
            USING ERRCODE = '23514';
    END IF;

    SELECT execution.status INTO execution_status
      FROM public.evm_sweep_leg_executions AS execution
     WHERE execution.id = NEW.evm_sweep_leg_execution_id
       AND execution.fee_reservation_id = NEW.fee_reservation_id;
    IF NOT FOUND OR execution_status NOT IN ('broadcast','settled') THEN
        RAISE EXCEPTION 'EVM sweep fee settlement requires a broadcast leg of its own hold'
            USING ERRCODE = '23514';
    END IF;

    SELECT posting.direction, posting.project_asset_account_id,
           posting.chain_asset_id, posting.role, posting.amount
      INTO posting_direction, posting_account, posting_asset,
           posting_role, posting_amount
      FROM public.project_asset_postings AS posting
     WHERE posting.id = NEW.project_asset_posting_id;
    IF NOT FOUND OR
       posting_direction <> 'debit' OR
       posting_role <> 'network_fee' OR
       posting_account IS DISTINCT FROM hold_account OR
       posting_asset IS DISTINCT FROM hold_asset OR
       posting_amount IS DISTINCT FROM NEW.amount THEN
        RAISE EXCEPTION 'EVM sweep fee settlement requires the exact native-fee debit on its hold account'
            USING ERRCODE = '23514';
    END IF;

    -- The aggregate ceiling. Each leg alone may be well within the hold while
    -- the pair exceeds it, and that is precisely the overspend to refuse.
    SELECT COALESCE(sum(settlement.amount), 0) INTO settled_total
      FROM public.evm_sweep_fee_settlements AS settlement
     WHERE settlement.fee_reservation_id = NEW.fee_reservation_id;
    IF settled_total + NEW.amount > hold_amount THEN
        RAISE EXCEPTION 'EVM sweep fee settlements exceed their reserved maximum'
            USING ERRCODE = '23514';
    END IF;

    RETURN NEW;
END;
$$;

CREATE TRIGGER evm_sweep_fee_settlements_guard
BEFORE INSERT OR UPDATE OR DELETE ON public.evm_sweep_fee_settlements
FOR EACH ROW
EXECUTE FUNCTION public.protect_evm_sweep_fee_settlement();

-- The hold is now consumed against the fan-out, not against one posting.
-- settlement_posting_id keeps its meaning as the posting that completed the
-- hold, which is the last leg's; the amount rule moves to the sum.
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
            NEW.release_reason_code = 'session_cancelled' AND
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

-- ── The commit-time barrier learns to count legs ───────────────────────────
--
-- Migration 28 could say "a settled leg means a consumed hold" because a sweep
-- had exactly one leg. With two, the top-up settles while the hold is still
-- active and paying for the token transfer. The rule that replaces it is
-- stricter, not looser: a hold is consumed if and only if every leg its plan
-- called for has settled.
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

GRANT SELECT ON public.evm_sweep_fee_settlements TO fiatless_sweep_writer;
GRANT SELECT ON public.evm_sweep_fee_settlements TO fiatless_runtime;
GRANT INSERT (
    id, fee_reservation_id, evm_sweep_leg_execution_id,
    project_asset_posting_id, project_id, blockchain_id, amount,
    settled_by, settled_at, created_at
) ON public.evm_sweep_fee_settlements TO fiatless_sweep_writer;

COMMIT;
