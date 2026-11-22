BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this rollback must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Rollback: the superseded state and its link go; the lock and the evidence guard are the previous head's.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_items,
           public.evm_sweep_fee_reservations,
           public.evm_sweep_leg_executions,
           public.evm_sweep_signed_transaction_intents,
           public.evm_sweep_native_plans,
           public.evm_sweep_erc20_plans,
           public.evm_sweep_erc20_plan_legs,
           public.evm_sweep_balance_observations,
           public.evm_sweep_erc20_balance_observations,
           public.evm_sweep_nonce_allocations,
           public.evm_sweep_transaction_links,
           public.evm_sweep_fee_settlements
    IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.market_rate_provider_polls, public.market_rate_observations,
           public.market_rate_source_states
    IN ACCESS EXCLUSIVE MODE;

DO $evidence$
DECLARE
    relation text;
    occupied boolean;
    witness text := NULL;
BEGIN
    FOR relation IN
        SELECT c.relname
          FROM pg_class c
          JOIN pg_namespace n ON n.oid = c.relnamespace
         WHERE n.nspname = 'public'
           AND c.relkind = 'r'
           AND c.relname <> 'schema_migrations'
         ORDER BY c.relname
    LOOP
        IF relation = 'admin_roles' THEN
            EXECUTE format(
                'SELECT EXISTS (SELECT 1 FROM public.%I'
                '  WHERE name <> %L OR permissions <> %L::jsonb)',
                relation, 'security_admin', '["*"]') INTO occupied;
        ELSE
            EXECUTE format('SELECT EXISTS (SELECT 1 FROM public.%I)', relation)
              INTO occupied;
        END IF;
        IF occupied THEN
            witness := relation;
            EXIT;
        END IF;
    END LOOP;

    IF witness IS NOT NULL THEN
        RAISE EXCEPTION
            'refusing to roll back the v1 baseline: public.% still holds rows', witness
            USING ERRCODE = '55000',
                  HINT = 'Export the data first, or repair forward with a new migration.';
    END IF;
END;
$evidence$;

-- The constraints and the function as the catalog held them before this version.
ALTER TABLE public.deposit_gap_incidents
    DROP CONSTRAINT ck_deposit_gap_incidents_superseded,
    DROP CONSTRAINT ck_deposit_gap_incidents_credit,
    ADD CONSTRAINT ck_deposit_gap_incidents_credit CHECK ((((status = 'credited'::text) = (posting_id IS NOT NULL)) AND ((posting_id IS NULL) = (audit_event_id IS NULL)) AND ((posting_id IS NULL) = (console_audit_event_id IS NULL)) AND ((posting_id IS NULL) = (credited_by IS NULL)) AND ((posting_id IS NULL) = (credit_reason IS NULL)) AND ((credit_tx_hash IS NULL) OR (posting_id IS NOT NULL)) AND ((status <> 'credited'::text) OR (kind = 'deposit_gap'::text)) AND ((credited_by IS NULL) OR (btrim(credited_by) <> ''::text)) AND ((credit_reason IS NULL) OR (btrim(credit_reason) <> ''::text)) AND ((credit_tx_hash IS NULL) OR (btrim(credit_tx_hash) <> ''::text)))),
    DROP CONSTRAINT ck_deposit_gap_incidents_status,
    ADD CONSTRAINT ck_deposit_gap_incidents_status CHECK ((status = ANY (ARRAY['open'::text, 'credited'::text, 'resolved'::text]))),
    DROP CONSTRAINT uq_deposit_gap_incidents_reversal,
    DROP CONSTRAINT fk_deposit_gap_incidents_reversal,
    DROP COLUMN reversal_posting_id;

CREATE OR REPLACE FUNCTION public.guard_deposit_gap_incident()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'deposit gap incidents are evidence and are never deleted'
            USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'INSERT' THEN
        IF NEW.status <> 'open' THEN
            RAISE EXCEPTION 'a deposit gap incident opens open'
                USING ERRCODE = '23514';
        END IF;
        RETURN NEW;
    END IF;
    IF OLD.status <> 'open' THEN
        RAISE EXCEPTION 'deposit gap incident % is already %', OLD.id, OLD.status
            USING ERRCODE = '55000';
    END IF;
    IF (NEW.id, NEW.blockchain_id, NEW.deposit_wallet_id, NEW.chain_asset_id, NEW.kind, NEW.detected_at)
       IS DISTINCT FROM (OLD.id, OLD.blockchain_id, OLD.deposit_wallet_id, OLD.chain_asset_id, OLD.kind, OLD.detected_at)
    THEN
        RAISE EXCEPTION 'a deposit gap incident keeps its wallet, asset and kind'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status = 'credited' THEN
        IF (NEW.position, NEW.block_hash, NEW.chain_balance, NEW.ledger_balance, NEW.delta)
           IS DISTINCT FROM (OLD.position, OLD.block_hash, OLD.chain_balance, OLD.ledger_balance, OLD.delta) THEN
            RAISE EXCEPTION 'a deposit gap is credited as it was last compared'
                USING ERRCODE = '55000';
        END IF;
        IF NOT EXISTS (
            SELECT 1 FROM public.project_asset_postings AS posting
             WHERE posting.id = NEW.posting_id
               AND posting.blockchain_id = NEW.blockchain_id
               AND posting.chain_asset_id = NEW.chain_asset_id
               AND posting.source_type = 'operator_adjustment'
               AND posting.direction = 'credit'
               AND posting.amount = NEW.delta
               AND posting.audit_event_id = NEW.audit_event_id) THEN
            RAISE EXCEPTION 'a deposit gap credit must be the adjustment that credits its gap'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$function$;

COMMIT;
