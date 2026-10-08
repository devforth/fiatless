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

-- Every active deposit wallet is read on chain and compared with the ledger. A difference is an incident; a
-- deposit nobody decoded is credited to the wallet's customer only through an audited door, never automatically.

-- The latest reading of one wallet's asset and the one before it: the pair is compared once.
CREATE TABLE public.deposit_balance_readings (
    deposit_wallet_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    blockchain_id uuid NOT NULL,
    -- The balance answers for one position in [from_position, to_position]; one position when the read named it.
    from_position bigint NOT NULL,
    to_position bigint NOT NULL,
    block_hash text,
    balance numeric NOT NULL,
    read_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    earlier_from_position bigint,
    earlier_to_position bigint,
    earlier_block_hash text,
    earlier_balance numeric,
    -- NULL while the pair waits for its partner, the scanner or a confirmation.
    compared_at timestamp with time zone,
    CONSTRAINT deposit_balance_readings_pkey PRIMARY KEY (deposit_wallet_id, chain_asset_id),
    CONSTRAINT fk_deposit_balance_readings_wallet
        FOREIGN KEY (deposit_wallet_id, blockchain_id) REFERENCES public.deposit_wallets (id, blockchain_id),
    CONSTRAINT fk_deposit_balance_readings_asset
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT ck_deposit_balance_readings_window CHECK (from_position >= 0 AND to_position >= from_position),
    CONSTRAINT ck_deposit_balance_readings_balance CHECK (
        balance >= 0 AND balance <> 'Infinity'::numeric AND balance::text <> 'NaN'),
    CONSTRAINT ck_deposit_balance_readings_earlier CHECK (
        (earlier_balance IS NULL) = (earlier_from_position IS NULL)
        AND (earlier_balance IS NULL) = (earlier_to_position IS NULL)
        AND (earlier_block_hash IS NULL OR earlier_balance IS NOT NULL)
        AND (earlier_balance IS NULL OR (earlier_balance >= 0 AND earlier_balance <> 'Infinity'::numeric
             AND earlier_balance::text <> 'NaN' AND earlier_from_position >= 0
             AND earlier_to_position >= earlier_from_position))),
    CONSTRAINT ck_deposit_balance_readings_hashes CHECK (
        (block_hash IS NULL OR btrim(block_hash) <> '') AND (earlier_block_hash IS NULL OR btrim(earlier_block_hash) <> '')),
    -- Only a pair is compared.
    CONSTRAINT ck_deposit_balance_readings_compared CHECK (compared_at IS NULL OR earlier_balance IS NOT NULL)
);

ALTER TABLE public.deposit_balance_readings OWNER TO fiatless_schema_owner;

CREATE INDEX idx_deposit_balance_readings_pairs
    ON public.deposit_balance_readings (blockchain_id) WHERE compared_at IS NULL AND earlier_balance IS NOT NULL;

-- When a wallet's last read left an asset unread; NULL once read in full. It waits before its next read.
CREATE TABLE public.deposit_balance_read_failures (
    deposit_wallet_id uuid NOT NULL,
    failed_at timestamp with time zone,
    CONSTRAINT deposit_balance_read_failures_pkey PRIMARY KEY (deposit_wallet_id),
    CONSTRAINT fk_deposit_balance_read_failures_wallet
        FOREIGN KEY (deposit_wallet_id) REFERENCES public.deposit_wallets (id)
);

ALTER TABLE public.deposit_balance_read_failures OWNER TO fiatless_schema_owner;

-- One per wallet and asset while open. delta is chain minus ledger: a deposit gap is above zero, the alarm below.
CREATE TABLE public.deposit_gap_incidents (
    id uuid NOT NULL DEFAULT gen_random_uuid(),
    blockchain_id uuid NOT NULL,
    deposit_wallet_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    kind text NOT NULL,
    -- The latest comparison while open; frozen once credited or resolved.
    position bigint NOT NULL,
    block_hash text,
    chain_balance numeric NOT NULL,
    ledger_balance numeric NOT NULL,
    delta numeric NOT NULL,
    status text NOT NULL DEFAULT 'open',
    detected_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    last_seen_at timestamp with time zone NOT NULL DEFAULT clock_timestamp(),
    closed_at timestamp with time zone,
    -- The credit, all or nothing: the adjustment, its audit row, and the person behind it.
    posting_id uuid,
    audit_event_id uuid,
    console_audit_event_id uuid,
    credited_by text,
    credit_reason text,
    credit_tx_hash text,
    CONSTRAINT deposit_gap_incidents_pkey PRIMARY KEY (id),
    CONSTRAINT fk_deposit_gap_incidents_wallet
        FOREIGN KEY (deposit_wallet_id, blockchain_id) REFERENCES public.deposit_wallets (id, blockchain_id),
    CONSTRAINT fk_deposit_gap_incidents_asset
        FOREIGN KEY (chain_asset_id, blockchain_id) REFERENCES public.chain_assets (id, blockchain_id),
    CONSTRAINT fk_deposit_gap_incidents_posting FOREIGN KEY (posting_id) REFERENCES public.project_asset_postings (id),
    CONSTRAINT fk_deposit_gap_incidents_audit FOREIGN KEY (audit_event_id) REFERENCES public.audit_events (id),
    CONSTRAINT uq_deposit_gap_incidents_posting UNIQUE (posting_id),
    CONSTRAINT uq_deposit_gap_incidents_console_audit UNIQUE (console_audit_event_id),
    CONSTRAINT ck_deposit_gap_incidents_kind CHECK (kind IN ('deposit_gap', 'ledger_above_chain')),
    CONSTRAINT ck_deposit_gap_incidents_status CHECK (status IN ('open', 'credited', 'resolved')),
    CONSTRAINT ck_deposit_gap_incidents_delta CHECK (
        delta = chain_balance - ledger_balance AND delta <> 0 AND (kind = 'deposit_gap') = (delta > 0)),
    CONSTRAINT ck_deposit_gap_incidents_figures CHECK (
        position >= 0 AND chain_balance >= 0 AND chain_balance <> 'Infinity'::numeric
        AND ledger_balance <> 'Infinity'::numeric AND ledger_balance <> '-Infinity'::numeric
        AND (block_hash IS NULL OR btrim(block_hash) <> '') AND last_seen_at >= detected_at),
    CONSTRAINT ck_deposit_gap_incidents_closed CHECK (
        (status = 'open') = (closed_at IS NULL) AND (closed_at IS NULL OR closed_at >= detected_at)),
    CONSTRAINT ck_deposit_gap_incidents_credit CHECK (
        (status = 'credited') = (posting_id IS NOT NULL)
        AND (posting_id IS NULL) = (audit_event_id IS NULL)
        AND (posting_id IS NULL) = (console_audit_event_id IS NULL)
        AND (posting_id IS NULL) = (credited_by IS NULL)
        AND (posting_id IS NULL) = (credit_reason IS NULL)
        AND (credit_tx_hash IS NULL OR posting_id IS NOT NULL)
        AND (status <> 'credited' OR kind = 'deposit_gap')
        AND (credited_by IS NULL OR btrim(credited_by) <> '')
        AND (credit_reason IS NULL OR btrim(credit_reason) <> '')
        AND (credit_tx_hash IS NULL OR btrim(credit_tx_hash) <> ''))
);

ALTER TABLE public.deposit_gap_incidents OWNER TO fiatless_schema_owner;

CREATE UNIQUE INDEX uq_deposit_gap_incidents_open
    ON public.deposit_gap_incidents (deposit_wallet_id, chain_asset_id) WHERE status = 'open';
CREATE INDEX idx_deposit_gap_incidents_credited
    ON public.deposit_gap_incidents (deposit_wallet_id, chain_asset_id) WHERE status = 'credited';

-- An incident is evidence. While open it follows the latest comparison; it leaves open once, credited or resolved,
-- and a credit is the one adjustment that credits exactly the gap the operator saw.
CREATE FUNCTION public.guard_deposit_gap_incident() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog'
    AS $$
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
$$;

ALTER FUNCTION public.guard_deposit_gap_incident() OWNER TO fiatless_schema_owner;

CREATE TRIGGER deposit_gap_incidents_guard
    BEFORE INSERT OR UPDATE OR DELETE ON public.deposit_gap_incidents
    FOR EACH ROW EXECUTE FUNCTION public.guard_deposit_gap_incident();

-- A credited gap is the wallet's money as surely as a decoded deposit: the console's balance counts it, and a wallet
-- whose only money is a credited gap is listed too.
CREATE OR REPLACE VIEW public.wallet_asset_balances AS
SELECT
    wallet.id                          AS wallet_id,
    wallet.address                     AS address,
    meta.blockchain_id                 AS blockchain_id,
    asset.id                           AS chain_asset_id,
    asset.asset_key                    AS asset_key,
    asset.standard                     AS standard,
    asset.decimals                     AS decimals,
    coin.code                          AS coin_code,
    COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol,
    COALESCE(coin.name, token.name, asset.asset_key)     AS asset_name,
    COALESCE(coin.logo_url, token.logo_url)              AS logo_url,
    COALESCE(SUM(effect.amount) FILTER (
        WHERE event.status = 'canonical'
          AND event.finality IN ('confirmed', 'finalized')
          AND chain_tx.state = 'confirmed'), 0)
      + COALESCE((
        SELECT sum(gap.delta)
          FROM public.deposit_gap_incidents AS gap
          JOIN public.deposit_wallets AS credited ON credited.id = gap.deposit_wallet_id
         WHERE credited.wallet_id = wallet.id AND gap.chain_asset_id = asset.id
           AND gap.status = 'credited'), 0)              AS confirmed_amount,
    COALESCE(SUM(effect.amount) FILTER (
        WHERE event.status = 'canonical'
          AND chain_tx.state IN ('detected', 'confirming')), 0) AS pending_amount,
    count(DISTINCT chain_tx.id) FILTER (WHERE chain_tx.state <> 'reverted') AS transaction_count,
    max(event.event_time) FILTER (WHERE chain_tx.state <> 'reverted')       AS last_activity_at,
    history.status                                       AS history_sync_status,
    COALESCE(history.status = 'completed', false)        AS history_complete
  FROM public.wallets AS wallet
  JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  LEFT JOIN public.deposit_wallets AS deposit
    ON deposit.id = wallet.id AND deposit.wallet_id = wallet.id
   AND deposit.blockchain_id = meta.blockchain_id
  CROSS JOIN LATERAL (
    SELECT CASE WHEN deposit.id IS NOT NULL THEN deposit.history_sync_status
                WHEN wallet.address = meta.main_wallet THEN meta.history_sync_status
           END AS status
  ) AS history
  JOIN public.chain_effects AS effect
    ON effect.blockchain_id = meta.blockchain_id
   AND CASE WHEN runtime.namespace = 'eip155'
            THEN lower(effect.address) = lower(wallet.address)
            ELSE effect.address = wallet.address END
  JOIN public.chain_events AS event
    ON event.id = effect.event_id AND event.blockchain_id = effect.blockchain_id
  JOIN public.chain_transactions AS chain_tx
    ON chain_tx.id = event.chain_transaction_id AND chain_tx.blockchain_id = event.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = effect.chain_asset_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE effect.kind IN ('balance_delta', 'fee')
 GROUP BY wallet.id, wallet.address, meta.blockchain_id, asset.id, asset.asset_key,
          asset.standard, asset.decimals, coin.code, coin.symbol, token.symbol, coin.name,
          token.name, coin.logo_url, token.logo_url, history.status
UNION ALL
SELECT wallet.id, wallet.address, meta.blockchain_id, asset.id, asset.asset_key, asset.standard, asset.decimals,
       coin.code, COALESCE(coin.symbol, token.symbol, asset.asset_key), COALESCE(coin.name, token.name, asset.asset_key),
       COALESCE(coin.logo_url, token.logo_url), sum(gap.delta), 0, 0, NULL::timestamp with time zone,
       deposit.history_sync_status, deposit.history_sync_status = 'completed'
  FROM public.deposit_gap_incidents AS gap
  JOIN public.deposit_wallets AS deposit ON deposit.id = gap.deposit_wallet_id
  JOIN public.wallets AS wallet ON wallet.id = deposit.wallet_id
  JOIN public.wallet_meta AS meta ON meta.id = wallet.meta_id
  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = meta.blockchain_id
  JOIN public.chain_assets AS asset ON asset.id = gap.chain_asset_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id
 WHERE gap.status = 'credited'
   AND NOT EXISTS (
       SELECT 1 FROM public.chain_effects AS effect
        WHERE effect.blockchain_id = meta.blockchain_id AND effect.chain_asset_id = asset.id
          AND effect.kind IN ('balance_delta', 'fee')
          AND CASE WHEN runtime.namespace = 'eip155'
                   THEN lower(effect.address) = lower(wallet.address)
                   ELSE effect.address = wallet.address END)
 GROUP BY wallet.id, wallet.address, meta.blockchain_id, asset.id, asset.asset_key, asset.standard, asset.decimals,
          coin.code, coin.symbol, token.symbol, coin.name, token.name, coin.logo_url, token.logo_url,
          deposit.history_sync_status;

-- The console's list: the address stays behind the customer's own page and its field key.
CREATE VIEW public.deposit_gaps AS
SELECT gap.id, gap.blockchain_id, gap.deposit_wallet_id, deposit.external_id AS customer, gap.chain_asset_id,
       COALESCE(coin.symbol, token.symbol, asset.asset_key) AS symbol, asset.decimals,
       gap.kind, gap.status, gap.position, gap.block_hash,
       gap.chain_balance, gap.ledger_balance, gap.delta,
       gap.detected_at, gap.last_seen_at, gap.closed_at,
       gap.credited_by, gap.credit_reason, gap.credit_tx_hash, gap.posting_id, gap.audit_event_id
  FROM public.deposit_gap_incidents AS gap
  JOIN public.deposit_wallets AS deposit ON deposit.id = gap.deposit_wallet_id
  JOIN public.chain_assets AS asset ON asset.id = gap.chain_asset_id
  LEFT JOIN public.coins  AS coin  ON coin.id  = asset.coin_id
  LEFT JOIN public.tokens AS token ON token.id = asset.legacy_token_id;

ALTER VIEW public.deposit_gaps OWNER TO fiatless_schema_owner;

GRANT SELECT ON TABLE public.deposit_gaps TO fiatless_admin;
GRANT SELECT, INSERT, UPDATE ON TABLE public.deposit_balance_readings, public.deposit_balance_read_failures,
    public.deposit_gap_incidents TO fiatless_runtime;

DO $proof$
BEGIN
    IF NOT has_table_privilege('fiatless_admin', 'public.deposit_gaps', 'SELECT')
       OR has_table_privilege('fiatless_admin', 'public.deposit_gap_incidents', 'SELECT')
       OR NOT has_table_privilege('fiatless_runtime', 'public.deposit_gap_incidents', 'UPDATE')
       OR has_table_privilege('fiatless_runtime', 'public.deposit_gap_incidents', 'DELETE') THEN
        RAISE EXCEPTION 'deposit gap grants are not as intended'
            USING ERRCODE = '42501';
    END IF;
END;
$proof$;

COMMIT;
