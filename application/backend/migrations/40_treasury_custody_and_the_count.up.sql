BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 40 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 40 -- custody and the Count. A reading of what the treasury holds on chain at one
-- position, the worker's evaluation of it, and the counts an operator made of the gap. A count
-- pins its position: the treasury branch posts only what lies above the newest one. EVM joins
-- the branch; its first Count opens the gate.

-- One reading per network and asset; it only moves forward, and a new reading clears the evaluation.
CREATE TABLE public.treasury_custody (
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    chain_asset_id uuid NOT NULL,
    position bigint NOT NULL,
    block_hash text,
    source text NOT NULL,
    -- Exact, in asset units.
    treasury_balance numeric NOT NULL,
    read_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    evaluated_at timestamp with time zone,
    -- NULL once evaluated: the position is settled and treasury_counted is the ledger's treasury there.
    unsettled_reason text,
    treasury_counted numeric,
    CONSTRAINT treasury_custody_pkey PRIMARY KEY (blockchain_id, chain_asset_id),
    CONSTRAINT fk_treasury_custody_asset
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT ck_treasury_custody_position CHECK (position >= 0),
    CONSTRAINT ck_treasury_custody_block_hash CHECK (block_hash IS NULL OR btrim(block_hash) <> ''),
    CONSTRAINT ck_treasury_custody_source CHECK (source IN ('node', 'recorded')),
    CONSTRAINT ck_treasury_custody_balance CHECK (
        treasury_balance >= 0 AND treasury_balance::text NOT IN ('NaN', 'Infinity')),
    CONSTRAINT ck_treasury_custody_evaluation CHECK (
        (evaluated_at IS NULL AND unsettled_reason IS NULL AND treasury_counted IS NULL)
        OR (evaluated_at IS NOT NULL AND unsettled_reason IS NOT NULL AND btrim(unsettled_reason) <> ''
            AND treasury_counted IS NULL)
        OR (evaluated_at IS NOT NULL AND unsettled_reason IS NULL AND treasury_counted IS NOT NULL
            AND treasury_counted::text NOT IN ('NaN', 'Infinity', '-Infinity')))
);

ALTER TABLE public.treasury_custody OWNER TO fiatless_schema_owner;

-- An evaluation belongs to one reading: a reading that moves drops it, and a position never goes back.
CREATE FUNCTION public.guard_treasury_custody_reading() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id
       OR NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id THEN
        RAISE EXCEPTION 'a treasury custody reading keeps its network and asset'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.position < OLD.position THEN
        RAISE EXCEPTION 'treasury custody moves forward only: position % is behind %', NEW.position, OLD.position
            USING ERRCODE = '55000';
    END IF;
    IF (NEW.position, NEW.block_hash, NEW.source, NEW.treasury_balance)
       IS DISTINCT FROM (OLD.position, OLD.block_hash, OLD.source, OLD.treasury_balance) THEN
        NEW.evaluated_at := NULL;
        NEW.unsettled_reason := NULL;
        NEW.treasury_counted := NULL;
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.guard_treasury_custody_reading() OWNER TO fiatless_schema_owner;

CREATE TRIGGER treasury_custody_reading_guard
    BEFORE UPDATE ON public.treasury_custody
    FOR EACH ROW EXECUTE FUNCTION public.guard_treasury_custody_reading();

-- Insert-only: one row per Count, credited by exactly one operator_adjustment posting.
CREATE TABLE public.treasury_counts (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL REFERENCES public.blockchains(id),
    chain_asset_id uuid NOT NULL,
    position bigint NOT NULL,
    block_hash text,
    -- The reading at position, what the ledger counted for the treasury there, and the difference credited.
    treasury_custody numeric NOT NULL,
    counted numeric NOT NULL,
    gap numeric NOT NULL,
    posting_id uuid NOT NULL REFERENCES public.project_asset_postings(id),
    audit_event_id uuid NOT NULL REFERENCES public.audit_events(id),
    console_audit_event_id uuid NOT NULL REFERENCES public.audit_events(id),
    reason text NOT NULL,
    created_by text NOT NULL,
    created_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    CONSTRAINT treasury_counts_pkey PRIMARY KEY (id),
    CONSTRAINT fk_treasury_counts_asset
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT uq_treasury_counts_position UNIQUE (blockchain_id, chain_asset_id, position),
    CONSTRAINT uq_treasury_counts_posting UNIQUE (posting_id),
    CONSTRAINT uq_treasury_counts_audit_event UNIQUE (audit_event_id),
    CONSTRAINT uq_treasury_counts_console_audit_event UNIQUE (console_audit_event_id),
    CONSTRAINT ck_treasury_counts_position CHECK (position >= 0),
    CONSTRAINT ck_treasury_counts_block_hash CHECK (block_hash IS NULL OR btrim(block_hash) <> ''),
    CONSTRAINT ck_treasury_counts_amounts CHECK (
        treasury_custody >= 0 AND treasury_custody::text NOT IN ('NaN', 'Infinity')
        AND counted::text NOT IN ('NaN', 'Infinity', '-Infinity')
        AND gap > 0 AND gap = treasury_custody - counted),
    CONSTRAINT ck_treasury_counts_reason CHECK (btrim(reason) <> ''),
    CONSTRAINT ck_treasury_counts_created_by CHECK (btrim(created_by) <> '')
);

ALTER TABLE public.treasury_counts OWNER TO fiatless_schema_owner;

-- The pin only moves up, and a count is the adjustment it credits.
CREATE FUNCTION public.validate_treasury_count() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
BEGIN
    IF TG_OP <> 'INSERT' THEN
        RAISE EXCEPTION 'treasury counts are evidence and never change'
            USING ERRCODE = '55000';
    END IF;
    IF EXISTS (
        SELECT 1 FROM public.treasury_counts AS earlier
         WHERE earlier.blockchain_id = NEW.blockchain_id
           AND earlier.chain_asset_id = NEW.chain_asset_id
           AND earlier.position >= NEW.position) THEN
        RAISE EXCEPTION 'a treasury count at position % is not above the pin', NEW.position
            USING ERRCODE = '55000';
    END IF;
    IF NOT EXISTS (
        SELECT 1 FROM public.project_asset_postings AS posting
         WHERE posting.id = NEW.posting_id
           AND posting.blockchain_id = NEW.blockchain_id
           AND posting.chain_asset_id = NEW.chain_asset_id
           AND posting.source_type = 'operator_adjustment'
           AND posting.direction = 'credit'
           AND posting.amount = NEW.gap
           AND posting.audit_event_id = NEW.audit_event_id) THEN
        RAISE EXCEPTION 'a treasury count must be the adjustment that credits its gap'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

ALTER FUNCTION public.validate_treasury_count() OWNER TO fiatless_schema_owner;

CREATE TRIGGER treasury_counts_guard
    BEFORE INSERT OR UPDATE OR DELETE ON public.treasury_counts
    FOR EACH ROW EXECUTE FUNCTION public.validate_treasury_count();

CREATE TRIGGER treasury_counts_console_notify
    AFTER INSERT ON public.treasury_counts
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

CREATE TRIGGER treasury_custody_console_notify
    AFTER INSERT ON public.treasury_custody
    FOR EACH ROW EXECUTE FUNCTION public.notify_console_change();

-- A re-read of the same position and a re-evaluation to the same result change nothing a page shows.
CREATE TRIGGER treasury_custody_console_notify_update
    AFTER UPDATE OF position, block_hash, source, treasury_balance, unsettled_reason, treasury_counted
    ON public.treasury_custody
    FOR EACH ROW
    WHEN ((OLD.position, OLD.block_hash, OLD.source, OLD.treasury_balance, OLD.unsettled_reason,
           OLD.treasury_counted)
          IS DISTINCT FROM
          (NEW.position, NEW.block_hash, NEW.source, NEW.treasury_balance, NEW.unsettled_reason,
           NEW.treasury_counted))
    EXECUTE FUNCTION public.notify_console_change();

-- EVM joins, in its effects' spelling: they are stored lowercase, the main wallet in EIP-55.
CREATE OR REPLACE VIEW public.treasury_funding_networks AS
SELECT meta.blockchain_id, meta.id AS meta_id,
       (CASE WHEN runtime.namespace = 'eip155' THEN lower(meta.main_wallet)
             ELSE meta.main_wallet END)::character varying(255) AS address,
       meta.history_sync_status, treasury.id AS wallet_id, runtime.namespace
  FROM public.wallet_meta AS meta
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  JOIN public.wallets AS treasury
    ON treasury.meta_id = meta.id AND treasury.address = meta.main_wallet AND treasury."index" = 0
 WHERE (runtime.namespace IN ('tron', 'xrpl', 'solana', 'eip155')
        OR (runtime.namespace = 'bip122' AND meta.main_wallet ~ '^(bc|tb|bcrt)1[qp]'))
   AND NOT EXISTS (
       SELECT 1 FROM public.chain_signer_bindings AS binding
        WHERE binding.blockchain_id = meta.blockchain_id
          AND CASE WHEN runtime.namespace = 'eip155'
                   THEN lower(binding.main_address) <> lower(meta.main_wallet)
                   ELSE binding.main_address <> meta.main_wallet END);

-- EVM's history cannot certify its treasury, so no catch-up opens its gate: its first Count does.
CREATE OR REPLACE VIEW public.treasury_funding_status AS
SELECT meta.blockchain_id, asset.id AS chain_asset_id,
       (network.wallet_id IS NOT NULL AND gate.opened_at IS NOT NULL) AS counted,
       CASE WHEN network.wallet_id IS NOT NULL THEN gate.opened_at END AS counted_since,
       CASE
           WHEN network.wallet_id IS NULL THEN 'family_off'
           WHEN gate.opened_at IS NOT NULL THEN NULL
           WHEN network.namespace = 'eip155' THEN 'needs_count'
           WHEN network.history_sync_status <> 'completed' OR NOT EXISTS (
               SELECT 1
                 FROM public.history_backfill_jobs AS walk
                 JOIN public.history_backfill_job_assets AS snapshot
                   ON snapshot.history_backfill_job_id = walk.id
                WHERE walk.wallet_id = network.wallet_id AND walk.deposit_wallet_id IS NULL
                  AND walk.job_protocol = 1 AND walk.status = 'completed'
                  AND snapshot.chain_asset_id = asset.id) THEN 'history_incomplete'
           WHEN network.namespace = 'xrpl' AND NOT EXISTS (
               SELECT 1
                 FROM public.xrpl_account_reserves AS reading
                 JOIN public.chain_assets AS xrp
                   ON xrp.blockchain_id = reading.blockchain_id AND xrp.standard = 'native'
                WHERE reading.blockchain_id = network.blockchain_id
                  AND reading.account_address = network.address
                  AND reading.xrp_balance_drops = (
                      SELECT COALESCE(sum(effect.amount), 0) * power(10::numeric, xrp.decimals)
                        FROM public.chain_effects AS effect
                        JOIN public.chain_events AS event
                          ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
                       WHERE effect.chain_asset_id = xrp.id
                         AND effect.address = reading.account_address
                         AND effect.kind IN ('balance_delta', 'fee')
                         AND event.status = 'canonical'
                         AND event.finality IN ('confirmed', 'finalized')
                         AND event.block_position <= reading.observed_ledger)) THEN 'history_unproven'
           WHEN refusal.refused_at IS NOT NULL THEN 'over_the_cap'
           ELSE 'catching_up'
       END AS reason
  FROM public.wallet_meta AS meta
  JOIN public.chain_assets AS asset ON asset.blockchain_id = meta.blockchain_id
  LEFT JOIN public.treasury_funding_networks AS network ON network.meta_id = meta.id
  LEFT JOIN public.treasury_funding_gates AS gate
    ON gate.blockchain_id = asset.blockchain_id AND gate.chain_asset_id = asset.id
  LEFT JOIN public.treasury_funding_refusals AS refusal
    ON refusal.blockchain_id = asset.blockchain_id AND refusal.chain_asset_id = asset.id;

GRANT SELECT, INSERT, UPDATE ON public.treasury_custody TO fiatless_runtime;
GRANT SELECT, INSERT ON public.treasury_counts TO fiatless_runtime;
GRANT SELECT ON public.treasury_custody, public.treasury_counts TO fiatless_admin;

COMMIT;
