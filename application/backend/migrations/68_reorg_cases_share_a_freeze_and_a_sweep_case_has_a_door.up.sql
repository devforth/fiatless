BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Payout and sweep reorg cases share a freeze under either word; it thaws once no unresolved case fences the account.
CREATE FUNCTION public.reorg_case_fences_account(checked_account_id uuid) RETURNS boolean
    LANGUAGE sql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
        SELECT 1
          FROM public.outbound_canonical_reorg_account_fences AS fence
          JOIN public.outbound_canonical_reorg_cases AS owner ON owner.id = fence.case_id
         WHERE fence.project_asset_account_id = checked_account_id
           AND owner.status <> 'resolved'
    ) OR EXISTS (
        SELECT 1
          FROM public.evm_sweep_canonical_reorg_account_fences AS fence
          JOIN public.evm_sweep_canonical_reorg_cases AS owner ON owner.id = fence.case_id
         WHERE fence.project_asset_account_id = checked_account_id
           AND owner.status <> 'resolved'
    )
$$;

GRANT EXECUTE ON FUNCTION public.reorg_case_fences_account(uuid) TO fiatless_runtime;

CREATE OR REPLACE FUNCTION public.validate_new_outbound_canonical_reorg_account_fence() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    case_status VARCHAR(32);
    case_withdrawal UUID;
    case_generation BIGINT;
    account_status VARCHAR(16);
    account_reason VARCHAR(100);
BEGIN
    SELECT reorg.status, reorg.withdrawal_id, intent.signing_generation
      INTO case_status, case_withdrawal, case_generation
      FROM outbound_canonical_reorg_cases reorg
      JOIN signed_transaction_intents intent
        ON intent.id = reorg.signed_transaction_intent_id
     WHERE reorg.id = NEW.case_id
       AND reorg.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'account fence requires an unresolved canonical reorg case'
            USING ERRCODE = '23514';
    END IF;

    SELECT account.status, account.status_reason_code
      INTO account_status, account_reason
      FROM project_asset_accounts account
     WHERE account.id = NEW.project_asset_account_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    -- A sweep leg's reorg freeze counts: the payout's case joins it.
    IF NOT FOUND OR account_status <> 'frozen' OR account_reason IS NULL OR
       account_reason NOT IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg') THEN
        RAISE EXCEPTION 'canonical reorg account fence requires its matching fail-closed frozen account'
            USING ERRCODE = '23514';
    END IF;

    -- The generation is the whole point. An earlier attempt's hold sits on the
    -- same account with the same purpose and was RELEASED without ever paying
    -- for this transaction; fencing against it would say this case owns money it
    -- never spent.
    IF NOT EXISTS (
        SELECT 1
          FROM withdrawal_reservations reservation
         WHERE reservation.withdrawal_id = case_withdrawal
           AND reservation.generation = case_generation
           AND reservation.project_asset_account_id = NEW.project_asset_account_id
           AND reservation.blockchain_id = NEW.blockchain_id
           AND reservation.chain_asset_id = NEW.chain_asset_id
           AND reservation.purpose = NEW.purpose
    ) THEN
        RAISE EXCEPTION 'canonical reorg account fence must own a withdrawal reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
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
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    -- A payout's reorg freeze counts: the sweep leg's case joins it.
    IF NOT FOUND OR account_status <> 'frozen' OR account_reason IS NULL OR
       account_reason NOT IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg') THEN
        RAISE EXCEPTION 'EVM sweep reorg account fence requires its matching fail-closed frozen account'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION public.validate_outbound_canonical_reorg_case_fences() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    current_status VARCHAR(32);
    case_generation BIGINT;
BEGIN
    SELECT status INTO current_status
      FROM outbound_canonical_reorg_cases
     WHERE id = NEW.id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    SELECT intent.signing_generation INTO case_generation
      FROM signed_transaction_intents intent
     WHERE intent.id = NEW.signed_transaction_intent_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'canonical reorg case lost the signed intent it names'
            USING ERRCODE = '55000';
    END IF;

    IF current_status <> 'resolved' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM outbound_canonical_reorg_account_fences fence
             WHERE fence.case_id = NEW.id
        ) OR EXISTS (
            SELECT 1
              FROM withdrawal_reservations reservation
             WHERE reservation.withdrawal_id = NEW.withdrawal_id
               AND reservation.generation = case_generation
               AND NOT EXISTS (
                   SELECT 1
                     FROM outbound_canonical_reorg_account_fences fence
                    WHERE fence.case_id = NEW.id
                      AND fence.project_asset_account_id = reservation.project_asset_account_id
                      AND fence.purpose = reservation.purpose
               )
        ) THEN
            RAISE EXCEPTION 'unresolved canonical reorg case must fence every reservation account'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN project_asset_accounts account ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND public.reorg_case_fences_account(fence.project_asset_account_id)
           AND (
               account.status <> 'frozen' OR account.status_reason_code IS NULL OR
               account.status_reason_code NOT IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg')
           )
    ) THEN
        RAISE EXCEPTION 'canonical reorg case account ownership and frozen state diverged'
            USING ERRCODE = '55000';
    END IF;

    -- A freeze no open case of either kind owns would stop the network for good.
    IF current_status = 'resolved' AND EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN project_asset_accounts account ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND account.status = 'frozen'
           AND account.status_reason_code IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg')
           AND NOT public.reorg_case_fences_account(fence.project_asset_account_id)
    ) THEN
        RAISE EXCEPTION 'a resolved canonical reorg case must thaw the accounts only it froze'
            USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    fenced_purposes INTEGER;
    current_status TEXT;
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
           AND public.reorg_case_fences_account(fence.project_asset_account_id)
           AND (
               account.status <> 'frozen' OR account.status_reason_code IS NULL OR
               account.status_reason_code NOT IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg')
           )
    ) THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg case account ownership and frozen state diverged'
            USING ERRCODE = '55000';
    END IF;

    SELECT status INTO current_status
      FROM public.evm_sweep_canonical_reorg_cases
     WHERE id = NEW.id;
    -- As for a payout's case: a freeze nobody owns would stop the network for good.
    IF current_status = 'resolved' AND EXISTS (
        SELECT 1
          FROM public.evm_sweep_canonical_reorg_account_fences AS fence
          JOIN public.project_asset_accounts AS account
            ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND account.status = 'frozen'
           AND account.status_reason_code IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg')
           AND NOT public.reorg_case_fences_account(fence.project_asset_account_id)
    ) THEN
        RAISE EXCEPTION 'a resolved EVM sweep canonical reorg case must thaw the accounts only it froze'
            USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$$;

CREATE OR REPLACE FUNCTION public.validate_outbound_canonical_reorg_account_state() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
DECLARE
    current_status VARCHAR(16);
    current_reason VARCHAR(100);
    owned BOOLEAN;
BEGIN
    SELECT status, status_reason_code
      INTO current_status, current_reason
      FROM project_asset_accounts
     WHERE id = NEW.id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    -- A payout's and a sweep leg's cases hold one freeze between them, under either word.
    owned := public.reorg_case_fences_account(NEW.id);
    IF owned AND (
        current_status <> 'frozen' OR current_reason IS NULL OR
        current_reason NOT IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg')
    ) THEN
        RAISE EXCEPTION 'account with an unresolved canonical reorg owner must remain fail-closed frozen'
            USING ERRCODE = '55000';
    END IF;
    IF current_status = 'frozen' AND
       current_reason IN ('outbound_canonical_reorg', 'evm_sweep_canonical_reorg') AND NOT owned THEN
        RAISE EXCEPTION 'canonical reorg account freeze requires an unresolved ownership link'
            USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$$;

-- A case the chain cannot end is ended by the audited door, which names why and whose audit row closed it.
ALTER TABLE public.evm_sweep_canonical_reorg_cases
    ADD COLUMN superseded_reason_code character varying(64),
    ADD COLUMN superseded_audit_event_id uuid;

ALTER TABLE public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT evm_sweep_canonical_reorg_cases_superseded_audit_event_id_fkey
        FOREIGN KEY (superseded_audit_event_id) REFERENCES public.audit_events(id) ON DELETE RESTRICT;

ALTER TABLE public.evm_sweep_canonical_reorg_cases
    DROP CONSTRAINT ck_evm_sweep_canonical_reorg_case_lifecycle;

ALTER TABLE public.evm_sweep_canonical_reorg_cases
    ADD CONSTRAINT ck_evm_sweep_canonical_reorg_case_lifecycle CHECK (
        (superseded_reason_code IS NULL AND superseded_audit_event_id IS NULL AND (
            (status = 'open' AND reappeared_at IS NULL AND operator_attention_at IS NULL AND resolved_at IS NULL
                AND attention_reason_code IS NULL) OR
            (status = 'reappeared' AND reappeared_at IS NOT NULL AND operator_attention_at IS NULL
                AND resolved_at IS NULL AND attention_reason_code IS NULL) OR
            (status = 'operator_attention' AND operator_attention_at IS NOT NULL AND resolved_at IS NULL
                AND attention_reason_code IS NOT NULL) OR
            (status = 'resolved' AND resolved_at IS NOT NULL AND reappeared_at IS NOT NULL
                AND operator_attention_at IS NULL AND attention_reason_code IS NULL)))
        OR (status = 'resolved' AND resolved_at IS NOT NULL
            AND superseded_reason_code IS NOT NULL AND superseded_reason_code ~ '^[a-z][a-z0-9_]*$'
            AND superseded_audit_event_id IS NOT NULL)
    );

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_canonical_reorg_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep canonical reorg cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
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
    -- operator_attention ends only through the audited door, which resolves the case as superseded.
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'open' AND NEW.status IN ('reappeared', 'operator_attention')) OR
        (OLD.status = 'reappeared' AND NEW.status IN ('resolved', 'operator_attention')) OR
        (OLD.status IN ('open', 'operator_attention') AND NEW.status = 'resolved' AND
         NEW.superseded_reason_code IS NOT NULL)
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep canonical reorg case transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    -- Nothing moves a reorg_pending leg once its case has ended.
    IF NEW.status = 'resolved' AND OLD.status <> 'resolved' AND EXISTS (
        SELECT 1
          FROM public.evm_sweep_leg_executions AS execution
         WHERE execution.id = NEW.evm_sweep_leg_execution_id
           AND execution.status = 'reorg_pending'
    ) THEN
        RAISE EXCEPTION 'an EVM sweep canonical reorg case ends only after its leg leaves reorg_pending'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
