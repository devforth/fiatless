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

-- The install's payout approval, one row: Off queues every payout, Auto (the shipped mode) holds one over a limit or
-- with no fresh USD rate, Manual holds every one. The limits are USD; changed_by stays NULL while the shipped ones stand.
CREATE TABLE public.payout_approval_settings (
    id boolean DEFAULT true NOT NULL,
    mode text NOT NULL,
    destination_24h_usd numeric NOT NULL,
    install_hour_usd numeric NOT NULL,
    install_day_usd numeric NOT NULL,
    install_hour_payouts integer NOT NULL,
    install_day_payouts integer NOT NULL,
    changed_by text,
    changed_at timestamp with time zone,
    CONSTRAINT payout_approval_settings_pkey PRIMARY KEY (id),
    CONSTRAINT ck_payout_approval_settings_one_row CHECK (id),
    CONSTRAINT ck_payout_approval_settings_mode CHECK (mode = ANY (ARRAY['off', 'auto', 'manual'])),
    -- NaN and Infinity sort above every number, so the ceiling refuses them too.
    CONSTRAINT ck_payout_approval_settings_limits CHECK (
        destination_24h_usd > 0 AND destination_24h_usd < 1e15 AND
        install_hour_usd > 0 AND install_hour_usd < 1e15 AND
        install_day_usd > 0 AND install_day_usd < 1e15 AND
        install_hour_payouts > 0 AND install_day_payouts > 0),
    CONSTRAINT ck_payout_approval_settings_change CHECK (
        (changed_by IS NULL AND changed_at IS NULL) OR
        (changed_by IS NOT NULL AND changed_at IS NOT NULL AND btrim(changed_by) <> ''))
);

INSERT INTO public.payout_approval_settings (
    mode, destination_24h_usd, install_hour_usd, install_day_usd, install_hour_payouts, install_day_payouts
) VALUES ('auto', 5000, 10000, 25000, 60, 500);

GRANT SELECT, INSERT, UPDATE ON public.payout_approval_settings TO fiatless_runtime;
GRANT SELECT ON public.payout_approval_settings TO fiatless_admin;

-- A payout held by the approval waits as needs_approval with its reason, before any claim, until an operator approves
-- it (approved_by, approved_at) or rejects it. usd_value is its USD value at the fresh rate it was created with, NULL
-- with none; the limits sum it.
ALTER TABLE public.withdrawals
    ADD COLUMN approval_reason text,
    ADD COLUMN approved_by text,
    ADD COLUMN approved_at timestamp with time zone,
    ADD COLUMN usd_value numeric,
    DROP CONSTRAINT withdrawals_status_check,
    ADD CONSTRAINT withdrawals_status_check CHECK (((status)::text = ANY (ARRAY[('needs_approval'::character varying)::text, ('queued'::character varying)::text, ('signing'::character varying)::text, ('broadcast'::character varying)::text, ('confirming'::character varying)::text, ('confirmed'::character varying)::text, ('failed'::character varying)::text]))),
    ADD CONSTRAINT ck_withdrawals_approval CHECK (
        (approval_reason IS NULL OR (kind = 'payout' AND btrim(approval_reason) <> '')) AND
        (status <> 'needs_approval' OR (approval_reason IS NOT NULL AND attempt_count = 0 AND
                                         chain_transaction_id IS NULL AND tx_hash IS NULL AND broadcast_at IS NULL)) AND
        ((approved_by IS NULL AND approved_at IS NULL) OR
         (approved_by IS NOT NULL AND approved_at IS NOT NULL AND approval_reason IS NOT NULL AND
          btrim(approved_by) <> '' AND approved_at >= created_at AND status <> 'needs_approval'))),
    ADD CONSTRAINT ck_withdrawals_usd_value CHECK (
        usd_value IS NULL OR (kind = 'payout' AND usd_value >= 0 AND (usd_value)::text <> ALL (ARRAY['NaN', 'Infinity'])));

-- Why a payout waited, its USD value and who let it go are set once, by its create and its approval; only an approval
-- queues a payout that waits for one.
-- The approval alerts' read: approved payouts alone.
CREATE INDEX idx_withdrawals_approved ON public.withdrawals USING btree (approved_at) WHERE (approved_at IS NOT NULL);
-- The limits' read under the install's lock: the payouts that went out without approval, which the limits bound, so a
-- flood of held payouts never lengthens it.
CREATE INDEX idx_withdrawals_payouts_without_approval ON public.withdrawals USING btree (created_at)
    WHERE (((kind)::text = 'payout'::text) AND (approval_reason IS NULL));

CREATE FUNCTION public.protect_withdrawal_approval()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
BEGIN
    IF NEW.approval_reason IS DISTINCT FROM OLD.approval_reason OR NEW.usd_value IS DISTINCT FROM OLD.usd_value OR
       ((NEW.approved_by IS DISTINCT FROM OLD.approved_by OR NEW.approved_at IS DISTINCT FROM OLD.approved_at) AND
        NOT (OLD.status = 'needs_approval' AND NEW.status = 'queued')) THEN
        RAISE EXCEPTION 'a payout''s approval record is set once'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'needs_approval' AND NEW.status = 'queued' AND NEW.approved_by IS NULL THEN
        RAISE EXCEPTION 'only an approval queues a payout that waits for one'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE TRIGGER withdrawals_approval_guard BEFORE UPDATE ON public.withdrawals
    FOR EACH ROW EXECUTE FUNCTION public.protect_withdrawal_approval();

CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    unchanged public.withdrawals;
    outcome_changed BOOLEAN := FALSE;
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.kind IS DISTINCT FROM OLD.kind OR
       NEW.source_wallet_id IS DISTINCT FROM OLD.source_wallet_id OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.max_fee_atomic IS DISTINCT FROM OLD.max_fee_atomic OR
       NEW.after_withdrawal_id IS DISTINCT FROM OLD.after_withdrawal_id OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.destination_type IS DISTINCT FROM OLD.destination_type OR
       NEW.destination_address IS DISTINCT FROM OLD.destination_address OR
       NEW.destination_tag IS DISTINCT FROM OLD.destination_tag OR
       NEW.destination_memo IS DISTINCT FROM OLD.destination_memo OR
       NEW.fee_policy IS DISTINCT FROM OLD.fee_policy OR
       NEW.requested_by IS DISTINCT FROM OLD.requested_by OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'withdrawal command identity is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status IN ('confirmed', 'failed') AND NEW.status IN ('confirmed', 'failed') AND
       NEW.status <> OLD.status AND
       (NEW.status = 'confirmed' OR NEW.failure_code IN ('protocol_execution_failed', 'failed_by_operator')) THEN
        unchanged := NEW;
        unchanged.status := OLD.status;
        unchanged.failure_code := OLD.failure_code;
        unchanged.failure_message := OLD.failure_message;
        unchanged.failure_retryable := OLD.failure_retryable;
        unchanged.completed_at := OLD.completed_at;
        unchanged.updated_at := OLD.updated_at;
        outcome_changed := unchanged IS NOT DISTINCT FROM OLD AND (EXISTS (
            SELECT 1
              FROM public.outbound_canonical_reorg_cases AS reorg
              JOIN public.chain_transactions AS landed
                ON landed.id = reorg.chain_transaction_id
               AND landed.blockchain_id = reorg.blockchain_id
             WHERE reorg.withdrawal_id = OLD.id
               AND reorg.status IN ('open', 'reappeared')
               AND landed.state = 'confirmed'
               AND NEW.failure_code IS DISTINCT FROM 'failed_by_operator'
               AND public.withdrawal_transaction_outcome(OLD.id, landed.id) = (NEW.status = 'confirmed')) OR (
            -- A confirmed Tron payout a reorg took that can land no more, failed by the reorg case's door.
            NEW.failure_code = 'failed_by_operator' AND
            public.tron_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) AND EXISTS (
                SELECT 1
                  FROM public.outbound_canonical_reorg_cases AS reorg
                  JOIN public.chain_transactions AS reverted
                    ON reverted.id = reorg.chain_transaction_id
                   AND reverted.blockchain_id = reorg.blockchain_id
                 WHERE reorg.withdrawal_id = OLD.id
                   AND reorg.status = 'open'
                   AND reorg.former_withdrawal_status = 'confirmed'
                   AND reverted.state = 'reverted')));
    END IF;

    IF OLD.status IN ('confirmed', 'failed') AND NEW IS DISTINCT FROM OLD AND
       NOT outcome_changed THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    -- Only its reconciliation case, or proof another transaction took the nonce, ends an EVM payout's live nonce.
    IF OLD.status = 'signing' AND NEW.status IN ('queued', 'failed') AND
       public.evm_payout_holds_a_live_nonce(OLD.id) THEN
        RAISE EXCEPTION 'an EVM payout holding a live nonce cannot leave signing unsent: its reconciliation case ends it'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        -- An operator's approval queues a payout that waited for one; a rejection fails it.
        (OLD.status = 'needs_approval' AND NEW.status IN ('queued', 'failed')) OR
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed')) OR
        -- A reorg took the transaction an unsettled payout was linked to at inclusion: unlinked, it waits as broadcast
        -- for that transaction, or another it signed, to land.
        (OLD.status = 'confirming' AND NEW.status = 'broadcast' AND NEW.chain_transaction_id IS NULL AND EXISTS (
             SELECT 1
               FROM public.chain_transactions AS reverted
              WHERE reverted.id = OLD.chain_transaction_id
                AND reverted.blockchain_id = OLD.blockchain_id
                AND reverted.state = 'reverted')) OR
        -- Version 31: every account-model family proves its own absence. The
        -- three read different sidecars and are exclusive by construction, each
        -- requiring an intent of its own family.
        (OLD.status = 'broadcast' AND NEW.status = 'queued' AND (
         public.xrpl_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.solana_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id) OR
         public.tron_signed_send_is_provably_absent(OLD.id, OLD.blockchain_id))) OR
        -- A queued XRPL withdrawal may follow its own transaction onto the
        -- chain, and only the exact hash it signed.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.signed_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.tx_hash
                -- Migration 68's guard, reproduced. A reverted row is not a
                -- landing; dropping this here would silently widen the XRPL
                -- lane while adding the Bitcoin one.
                AND landed.state <> 'reverted'
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.protocol = 'xrpl'
                AND signed.tx_hash = NEW.tx_hash)) OR
        -- And so may a queued Bitcoin withdrawal, over any of its own intents:
        -- they all spend one reservation, so they name one payment.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND EXISTS (
             SELECT 1
               FROM public.bitcoin_transaction_intents AS signed
               JOIN public.chain_transactions AS landed
                 ON landed.blockchain_id = signed.blockchain_id
                AND landed.tx_hash = signed.txid
              WHERE signed.withdrawal_id = OLD.id
                AND signed.blockchain_id = OLD.blockchain_id
                AND signed.txid = NEW.tx_hash
                AND landed.state <> 'reverted')) OR
        -- And over the confirmed transaction that spent its coins and paid its destination, which the spent-coins door
        -- confirms it on. With none the comparison is NULL, which would leave this whole test NULL and admit anything.
        (OLD.status = 'queued' AND NEW.status = 'broadcast' AND
         COALESCE(NEW.tx_hash = public.bitcoin_payout_paid_by(OLD.id, OLD.blockchain_id), FALSE)) OR
        outcome_changed
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

-- A payout that waited for approval says why in every event, as getPayout does.
CREATE OR REPLACE FUNCTION public.withdrawal_event_payload(withdrawal public.withdrawals)
 RETURNS jsonb
 LANGUAGE sql
 STABLE
 SET search_path TO 'pg_catalog'
AS $function$
    SELECT jsonb_strip_nulls(jsonb_build_object(
        'payout_id', withdrawal.id::text,
        'external_id', withdrawal.external_id,
        'network_id', withdrawal.blockchain_id::text,
        'network', (SELECT chain.code FROM public.blockchains AS blockchain
                      JOIN public.chains AS chain ON chain.id = blockchain.chain_id
                     WHERE blockchain.id = withdrawal.blockchain_id),
        'asset_id', withdrawal.chain_asset_id::text,
        'asset', (SELECT coin.code FROM public.chain_assets AS asset
                    JOIN public.coins AS coin ON coin.id = asset.coin_id
                   WHERE asset.id = withdrawal.chain_asset_id),
        'amount', withdrawal.amount::text,
        'status', withdrawal.status,
        'approval_reason', withdrawal.approval_reason,
        'transaction_id', withdrawal.chain_transaction_id::text,
        'tx_hash', withdrawal.tx_hash,
        'failure', CASE WHEN withdrawal.failure_code IS NOT NULL THEN jsonb_build_object(
            'code', withdrawal.failure_code, 'message', withdrawal.failure_message) END
    ));
$function$;

COMMIT;
