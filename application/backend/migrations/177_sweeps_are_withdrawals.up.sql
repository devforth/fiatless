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

-- A sweep and a gas top-up are withdrawals too: kind names which, and only a payout is a merchant's.
ALTER TABLE public.withdrawals
    DROP CONSTRAINT withdrawals_source_check,
    DROP COLUMN source,
    ADD COLUMN kind character varying(16) DEFAULT 'payout' NOT NULL,
    ADD COLUMN source_wallet_id uuid,
    ADD COLUMN source_address text,
    ADD COLUMN max_fee_atomic numeric,
    ADD COLUMN after_withdrawal_id uuid,
    ADD CONSTRAINT withdrawals_kind_check CHECK (kind IN ('payout', 'sweep', 'gas_top_up')),
    -- Each kind names each column IS NULL or IS NOT NULL: a CHECK passes on NULL.
    ADD CONSTRAINT ck_withdrawals_kind_shape CHECK (
        (kind = 'payout' AND source_wallet_id IS NULL AND source_address IS NULL AND max_fee_atomic IS NULL AND
         after_withdrawal_id IS NULL) OR
        (kind = 'sweep' AND source_wallet_id IS NOT NULL AND source_address IS NOT NULL AND
         max_fee_atomic IS NOT NULL AND external_id IS NULL) OR
        (kind = 'gas_top_up' AND source_wallet_id IS NULL AND source_address IS NULL AND max_fee_atomic IS NULL AND
         after_withdrawal_id IS NULL AND external_id IS NULL)),
    ADD CONSTRAINT ck_withdrawals_source_address CHECK (source_address IS NULL OR btrim(source_address) <> ''),
    ADD CONSTRAINT ck_withdrawals_max_fee_atomic CHECK (max_fee_atomic IS NULL OR (
        max_fee_atomic > 0 AND max_fee_atomic = trunc(max_fee_atomic) AND
        max_fee_atomic::text <> ALL (ARRAY['NaN', 'Infinity', '-Infinity']))),
    ADD CONSTRAINT fk_withdrawals_source_wallet FOREIGN KEY (source_wallet_id, blockchain_id)
        REFERENCES public.deposit_wallets(id, blockchain_id) ON DELETE RESTRICT,
    ADD CONSTRAINT fk_withdrawals_after_withdrawal FOREIGN KEY (after_withdrawal_id, blockchain_id)
        REFERENCES public.withdrawals(id, blockchain_id) ON DELETE RESTRICT;

-- One live sweep per deposit address (two would spend one balance) and one live gas top-up (two would pay one gap).
CREATE UNIQUE INDEX uq_withdrawals_live_sweep_source ON public.withdrawals USING btree (blockchain_id, source_address)
    WHERE kind = 'sweep' AND status IN ('queued', 'signing', 'broadcast', 'confirming');
CREATE UNIQUE INDEX uq_withdrawals_live_gas_top_up ON public.withdrawals USING btree (blockchain_id, destination_address)
    WHERE kind = 'gas_top_up' AND status IN ('queued', 'signing', 'broadcast', 'confirming');
CREATE INDEX idx_withdrawals_after_withdrawal ON public.withdrawals USING btree (after_withdrawal_id)
    WHERE after_withdrawal_id IS NOT NULL;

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
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.kind IS DISTINCT FROM OLD.kind OR
       NEW.source_wallet_id IS DISTINCT FROM OLD.source_wallet_id OR
       NEW.source_address IS DISTINCT FROM OLD.source_address OR
       NEW.max_fee_atomic IS DISTINCT FROM OLD.max_fee_atomic OR
       NEW.after_withdrawal_id IS DISTINCT FROM OLD.after_withdrawal_id OR
       NEW.amount IS DISTINCT FROM OLD.amount OR
       NEW.raw_amount IS DISTINCT FROM OLD.raw_amount OR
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
                   AND reorg.status IN ('open', 'operator_attention')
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
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed')) OR
        (OLD.status = 'signing' AND NEW.status IN ('queued', 'broadcast', 'failed')) OR
        (OLD.status = 'broadcast' AND NEW.status IN ('confirming', 'confirmed', 'failed')) OR
        (OLD.status = 'confirming' AND NEW.status IN ('confirmed', 'failed')) OR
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

CREATE OR REPLACE FUNCTION public.append_withdrawal_lifecycle_event()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog'
AS $function$
BEGIN
    -- An internal move is no merchant's, so it announces nothing.
    IF NEW.kind <> 'payout' OR (TG_OP = 'UPDATE' AND NEW.status IS NOT DISTINCT FROM OLD.status) OR
       NEW.status = 'signing' THEN
        RETURN NULL;
    END IF;

    -- The key names the status in its older spelling, so a status announced before keeps stopping a repeat.
    INSERT INTO public.outbox_events (
        id, deduplication_key, event_type, aggregate_type,
        aggregate_id, schema_version, payload, occurred_at, available_at,
        created_at
    ) VALUES (
        gen_random_uuid(),
        'withdrawal:' || NEW.id::text || ':withdrawal.' || NEW.status,
        'payout.' || NEW.status,
        'withdrawal',
        NEW.id::text,
        1,
        public.withdrawal_event_payload(NEW),
        NEW.updated_at,
        NEW.updated_at,
        clock_timestamp()
    )
    ON CONFLICT (deduplication_key) DO NOTHING;

    RETURN NULL;
END;
$function$;

CREATE OR REPLACE FUNCTION public.validate_new_withdrawal_reservation()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    account_status VARCHAR(16);
    withdrawal_status VARCHAR(16);
    withdrawal_kind VARCHAR(16);
    withdrawal_asset UUID;
    withdrawal_amount NUMERIC;
    current_fence BIGINT;
    current_owner VARCHAR(255);
    current_lease_expires_at TIMESTAMPTZ;
    asset_standard VARCHAR(32);
    posted_balance NUMERIC;
    reserved_balance NUMERIC;
BEGIN
    IF NEW.status <> 'active' THEN
        RAISE EXCEPTION 'new withdrawal reservation must be active'
            USING ERRCODE = '23514';
    END IF;

    SELECT status, kind, chain_asset_id, amount, lease_fencing_token, lease_owner,
           lease_expires_at
      INTO withdrawal_status, withdrawal_kind, withdrawal_asset, withdrawal_amount, current_fence,
           current_owner, current_lease_expires_at
      FROM public.withdrawals
     WHERE id = NEW.withdrawal_id
       AND blockchain_id = NEW.blockchain_id
     FOR UPDATE;
    IF NOT FOUND OR withdrawal_status <> 'signing' OR
       current_fence IS DISTINCT FROM NEW.withdrawal_fencing_token OR
       current_owner IS DISTINCT FROM NEW.reserved_by OR
       current_lease_expires_at IS NULL OR
       current_lease_expires_at <= clock_timestamp() THEN
        RAISE EXCEPTION 'withdrawal reservation was attempted by a stale, expired, or non-signing worker'
            USING ERRCODE = '40001';
    END IF;

    SELECT account.status
      INTO account_status
      FROM public.project_asset_accounts AS account
     WHERE account.id = NEW.project_asset_account_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'active' THEN
        RAISE EXCEPTION 'withdrawal reservation requires an active matching project asset account'
            USING ERRCODE = '23514';
    END IF;

    PERFORM public.validate_outbound_exact_asset_amount(
        NEW.chain_asset_id, NEW.blockchain_id, NEW.amount, NEW.raw_amount
    );

    IF NEW.purpose = 'principal' THEN
        -- A sweep's amount leaves a deposit address, not a ledger account: it holds only its fee.
        IF withdrawal_kind = 'sweep' THEN
            RAISE EXCEPTION 'a sweep holds no principal'
                USING ERRCODE = '23514', CONSTRAINT = 'sweep_holds_no_principal';
        END IF;
        IF NEW.chain_asset_id IS DISTINCT FROM withdrawal_asset OR
           NEW.amount IS DISTINCT FROM withdrawal_amount THEN
            RAISE EXCEPTION 'principal reservation must exactly match withdrawal asset and amount'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        SELECT standard
          INTO asset_standard
          FROM public.chain_assets
         WHERE id = NEW.chain_asset_id
           AND blockchain_id = NEW.blockchain_id;
        IF asset_standard IS DISTINCT FROM 'native' THEN
            RAISE EXCEPTION 'network-fee reservation must use the network native asset'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT COALESCE((SELECT balance.posted FROM public.project_asset_account_balances AS balance
                      WHERE balance.project_asset_account_id = NEW.project_asset_account_id), 0)
      INTO posted_balance;
    SELECT COALESCE(SUM(hold.amount), 0)
      INTO reserved_balance
      FROM public.active_project_asset_holds AS hold
     WHERE hold.project_asset_account_id = NEW.project_asset_account_id;
    IF posted_balance - reserved_balance < NEW.amount THEN
        RAISE EXCEPTION 'insufficient confirmed project asset balance for reservation'
            USING ERRCODE = '23514', CONSTRAINT = 'reservation_within_posted_balance';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.withdrawal_transfer_movement(p_withdrawal_id uuid, p_transaction_id uuid)
 RETURNS text
 LANGUAGE sql
 STABLE
 SET search_path TO 'pg_catalog'
AS $function$
    SELECT CASE
           WHEN NOT landed.succeeded THEN 'failed'
           WHEN EXISTS (
                SELECT 1
                  FROM public.chain_events AS event
                 WHERE event.chain_transaction_id = landed.id
                   AND event.blockchain_id = landed.blockchain_id
                   AND event.block_hash = landed.inclusion_block_hash
                   AND event.status = 'canonical'
                   AND event.finality IN ('confirmed', 'finalized')
                   AND (NOT payout.evm OR event.event_kind = CASE asset.standard WHEN 'native' THEN 'evm_native_transfer'
                                                                                ELSE 'evm_erc20_transfer' END)
                   AND (payout.issuer = withdrawal.destination_address OR EXISTS (
                        SELECT 1
                          FROM public.chain_effects AS credit
                         WHERE credit.event_id = event.id
                           AND credit.blockchain_id = event.blockchain_id
                           AND credit.chain_asset_id = withdrawal.chain_asset_id
                           AND credit.kind = 'balance_delta'
                           AND credit.amount = withdrawal.amount
                           AND CASE WHEN payout.evm THEN lower(credit.address) = lower(withdrawal.destination_address)
                                    ELSE credit.address = withdrawal.destination_address END
                           AND (payout.atomic IS NULL OR
                                CASE WHEN credit.raw_amount ~ '^[1-9][0-9]*$' AND length(credit.raw_amount) <= 78
                                     THEN credit.raw_amount::numeric END = payout.atomic)))
                   AND (runtime.namespace = 'bip122' OR payout.issuer = payout.sender OR EXISTS (
                        SELECT 1
                          FROM public.chain_effects AS debit
                         WHERE debit.event_id = event.id
                           AND debit.blockchain_id = event.blockchain_id
                           AND debit.chain_asset_id = withdrawal.chain_asset_id
                           AND debit.kind = 'balance_delta'
                           AND debit.amount = -withdrawal.amount
                           AND CASE WHEN payout.evm THEN lower(debit.address) = lower(payout.sender)
                                    ELSE debit.address = payout.sender END
                           AND (payout.atomic IS NULL OR
                                CASE WHEN debit.raw_amount ~ '^-[1-9][0-9]*$' AND length(debit.raw_amount) <= 79
                                     THEN debit.raw_amount::numeric END = -payout.atomic))))
                -- XRPL names a payout by its destination tag and destination as well.
                AND (runtime.namespace IS DISTINCT FROM 'xrpl'
                     OR public.xrpl_transfer_names_payout(p_withdrawal_id, p_transaction_id))
           THEN 'paid'
           WHEN public.withdrawal_transfer_shortfall(p_withdrawal_id, p_transaction_id) IS NOT NULL THEN 'short'
           -- Only a decoder whose allowlist revision held the asset can show that none of it moved; revisions only grow.
           WHEN EXISTS (
                SELECT 1
                  FROM public.chain_events AS event
                 WHERE event.chain_transaction_id = landed.id
                   AND event.blockchain_id = landed.blockchain_id
                   AND event.block_hash = landed.inclusion_block_hash
                   AND event.status <> 'orphaned'
                   AND event.allowlist_revision >= asset.registered_revision
           ) AND NOT EXISTS (
                SELECT 1
                  FROM public.chain_events AS event
                  JOIN public.chain_effects AS moved
                    ON moved.event_id = event.id
                   AND moved.blockchain_id = event.blockchain_id
                 WHERE event.chain_transaction_id = landed.id
                   AND event.blockchain_id = landed.blockchain_id
                   AND event.block_hash = landed.inclusion_block_hash
                   AND event.status <> 'orphaned'
                   AND moved.chain_asset_id = withdrawal.chain_asset_id
                   AND moved.kind = 'balance_delta')
           THEN 'nothing'
           ELSE 'unclear'
           END
      FROM public.withdrawals AS withdrawal
      JOIN public.chain_transactions AS landed
        ON landed.id = p_transaction_id
       AND landed.blockchain_id = withdrawal.blockchain_id
      JOIN public.chain_assets AS asset
        ON asset.id = withdrawal.chain_asset_id
       AND asset.blockchain_id = withdrawal.blockchain_id
      JOIN public.chain_signer_bindings AS signer
        ON signer.blockchain_id = withdrawal.blockchain_id
      LEFT JOIN public.chain_runtime_identities AS runtime
        ON runtime.blockchain_id = withdrawal.blockchain_id
     CROSS JOIN LATERAL (
        SELECT runtime.namespace IS NULL OR runtime.namespace = 'eip155' AS evm,
               -- A sweep's sender is its deposit address; everything else leaves the treasury.
               COALESCE(withdrawal.source_address, signer.main_address) AS sender,
               CASE WHEN asset.standard = 'xrpl_issued' THEN asset.identity ->> 'issuer' END AS issuer,
               CASE WHEN asset.amount_model = 'atomic_integer'
                    THEN withdrawal.amount * power(10::numeric, asset.decimals) END AS atomic) AS payout
     WHERE withdrawal.id = p_withdrawal_id
       AND landed.succeeded IS NOT NULL
$function$;

CREATE OR REPLACE FUNCTION public.validate_withdrawal_asset_and_amount()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    configured_model VARCHAR(32);
    configured_decimals INTEGER;
    configured_revision BIGINT;
    configured_state VARCHAR(32);
    configured_withdraw BOOLEAN;
    integer_part TEXT;
    fraction_part TEXT;
    significant_digits TEXT;
    first_nonzero INTEGER;
    adjusted_exponent INTEGER;
BEGIN
    SELECT asset.amount_model,
           asset.decimals,
           state.allowlist_revision,
           state.state,
           -- A sweep moves an asset its policy sweeps; a payout or a gas top-up one the treasury pays out.
           CASE WHEN NEW.kind = 'sweep' THEN state.sweep_enabled ELSE state.withdraw_enabled END
      INTO configured_model,
           configured_decimals,
           configured_revision,
           configured_state,
           configured_withdraw
      FROM chain_assets asset
      JOIN chain_asset_states state
        ON state.chain_asset_id = asset.id
       AND state.blockchain_id = asset.blockchain_id
     WHERE asset.id = NEW.chain_asset_id
       AND asset.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'withdrawal asset does not belong to requested blockchain'
            USING ERRCODE = '23503';
    END IF;
    IF configured_state <> 'active' OR NOT configured_withdraw THEN
        RAISE EXCEPTION 'withdrawal asset is not active for withdrawals'
            USING ERRCODE = '23514';
    END IF;
    IF configured_revision IS DISTINCT FROM NEW.allowlist_revision THEN
        RAISE EXCEPTION 'withdrawal allowlist revision is stale'
            USING ERRCODE = '23514';
    END IF;

    IF configured_model = 'atomic_integer' THEN
        IF trunc(NEW.amount * power(10::numeric, configured_decimals))
           IS DISTINCT FROM NEW.amount * power(10::numeric, configured_decimals) THEN
            RAISE EXCEPTION 'withdrawal amount exceeds asset decimal precision'
                USING ERRCODE = '23514';
        END IF;
    ELSIF configured_model = 'xrpl_decimal' THEN
        integer_part := split_part(NEW.raw_amount, '.', 1);
        fraction_part := CASE
            WHEN strpos(NEW.raw_amount, '.') > 0 THEN split_part(NEW.raw_amount, '.', 2)
            ELSE ''
        END;
        significant_digits := regexp_replace(
            rtrim(integer_part || fraction_part, '0'), '^0+', ''
        );
        IF length(significant_digits) = 0 OR length(significant_digits) > 16 THEN
            RAISE EXCEPTION 'XRPL issued amount exceeds canonical significant-digit range'
                USING ERRCODE = '23514';
        END IF;

        integer_part := ltrim(integer_part, '0');
        IF integer_part <> '' THEN
            adjusted_exponent := length(integer_part) - 1;
        ELSE
            first_nonzero := strpos(fraction_part, substr(significant_digits, 1, 1));
            adjusted_exponent := -first_nonzero;
        END IF;
        IF adjusted_exponent < -81 OR adjusted_exponent > 95 THEN
            RAISE EXCEPTION 'XRPL issued amount exceeds canonical exponent range'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'unsupported withdrawal amount model %', configured_model
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

-- A sweep leaves an active deposit wallet for the treasury; a gas top-up sends native to an active deposit wallet.
CREATE FUNCTION public.validate_withdrawal_kind() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $function$
BEGIN
    IF NEW.kind = 'sweep' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM public.deposit_wallets AS wallet
             WHERE wallet.id = NEW.source_wallet_id
               AND wallet.blockchain_id = NEW.blockchain_id
               AND wallet.status = 'active'
               AND wallet.address = NEW.source_address) THEN
            RAISE EXCEPTION 'a sweep leaves an active deposit wallet of its network, from that wallet''s address'
                USING ERRCODE = '23514', CONSTRAINT = 'sweep_leaves_an_active_deposit_wallet';
        END IF;
        IF NOT EXISTS (
            SELECT 1
              FROM public.chain_signer_bindings AS signer
             WHERE signer.blockchain_id = NEW.blockchain_id
               AND signer.main_address = NEW.destination_address) THEN
            RAISE EXCEPTION 'a sweep pays its network''s bound treasury'
                USING ERRCODE = '23514', CONSTRAINT = 'sweep_pays_the_treasury';
        END IF;
        IF NEW.after_withdrawal_id IS NOT NULL AND NOT EXISTS (
            SELECT 1
              FROM public.withdrawals AS top_up
             WHERE top_up.id = NEW.after_withdrawal_id
               AND top_up.blockchain_id = NEW.blockchain_id
               AND top_up.kind = 'gas_top_up'
               AND top_up.destination_address = NEW.source_address) THEN
            RAISE EXCEPTION 'a sweep waits only on a gas top-up of its own address'
                USING ERRCODE = '23514', CONSTRAINT = 'sweep_waits_on_its_own_gas_top_up';
        END IF;
    ELSIF NEW.kind = 'gas_top_up' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM public.chain_assets AS asset
             WHERE asset.id = NEW.chain_asset_id
               AND asset.blockchain_id = NEW.blockchain_id
               AND asset.standard = 'native') THEN
            RAISE EXCEPTION 'a gas top-up sends its network''s native asset'
                USING ERRCODE = '23514', CONSTRAINT = 'gas_top_up_is_native';
        END IF;
        IF NOT EXISTS (
            SELECT 1
              FROM public.deposit_wallets AS wallet
             WHERE wallet.blockchain_id = NEW.blockchain_id
               AND wallet.status = 'active'
               AND wallet.address = NEW.destination_address) THEN
            RAISE EXCEPTION 'a gas top-up reaches an active deposit wallet of its network'
                USING ERRCODE = '23514', CONSTRAINT = 'gas_top_up_reaches_a_deposit_wallet';
        END IF;
    END IF;
    RETURN NEW;
END;
$function$;

CREATE TRIGGER withdrawals_kind_guard BEFORE INSERT ON public.withdrawals
    FOR EACH ROW EXECUTE FUNCTION public.validate_withdrawal_kind();

-- A gas top-up commits only with the sweep that waits on it: alone it would send gas that nothing spends.
CREATE FUNCTION public.assert_gas_top_up_has_its_sweep() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $function$
BEGIN
    IF NOT EXISTS (
        SELECT 1
          FROM public.withdrawals AS sweep
         WHERE sweep.after_withdrawal_id = NEW.id
           AND sweep.blockchain_id = NEW.blockchain_id
           AND sweep.kind = 'sweep') THEN
        RAISE EXCEPTION 'gas top-up % commits only with the sweep that waits on it', NEW.id
            USING ERRCODE = '23514', CONSTRAINT = 'gas_top_up_commits_with_its_sweep';
    END IF;
    RETURN NULL;
END;
$function$;

CREATE CONSTRAINT TRIGGER withdrawals_gas_top_up_sweep_guard AFTER INSERT ON public.withdrawals
    DEFERRABLE INITIALLY DEFERRED
    FOR EACH ROW WHEN (NEW.kind = 'gas_top_up') EXECUTE FUNCTION public.assert_gas_top_up_has_its_sweep();

-- A withdrawal holds its sender's lane: a sweep its deposit address, everything else the treasury. The key is unchanged.
CREATE OR REPLACE VIEW public.active_evm_address_lanes AS
 SELECT DISTINCT blockchain_id,
    address,
    owner_kind,
    owner_id
   FROM ( SELECT withdrawal.blockchain_id,
                CASE
                    WHEN runtime.namespace::text = 'eip155'::text THEN lower(COALESCE(withdrawal.source_address, signer.main_address::text))
                    ELSE COALESCE(withdrawal.source_address, signer.main_address::text)
                END AS address,
            'withdrawal'::text AS owner_kind,
            withdrawal.id AS owner_id
           FROM withdrawals withdrawal
             JOIN chain_signer_bindings signer ON signer.blockchain_id = withdrawal.blockchain_id
             LEFT JOIN chain_runtime_identities runtime ON runtime.blockchain_id = withdrawal.blockchain_id
          WHERE withdrawal.status::text = 'signing'::text
        UNION ALL
         SELECT allocation.blockchain_id,
            allocation.address,
            'withdrawal'::text AS owner_kind,
            allocation.withdrawal_id AS owner_id
           FROM evm_nonce_allocations allocation
          WHERE allocation.status::text = ANY (ARRAY['allocated'::character varying::text, 'signed'::character varying::text, 'broadcast'::character varying::text, 'reconciliation_required'::character varying::text])
        UNION ALL
         SELECT reservation.blockchain_id,
            plan.source_address,
            'sweep'::text AS owner_kind,
            reservation.evm_sweep_item_id AS owner_id
           FROM evm_sweep_fee_reservations reservation
             JOIN evm_sweep_native_plans plan ON plan.id = reservation.native_plan_id
          WHERE reservation.status::text = 'active'::text
        UNION ALL
         SELECT reservation.blockchain_id,
            leg.from_address,
            'sweep'::text AS owner_kind,
            reservation.evm_sweep_item_id AS owner_id
           FROM evm_sweep_fee_reservations reservation
             JOIN evm_sweep_erc20_plan_legs leg ON leg.erc20_plan_id = reservation.erc20_plan_id
          WHERE reservation.status::text = 'active'::text AND NOT (EXISTS ( SELECT 1
                   FROM evm_sweep_leg_executions settled
                  WHERE settled.fee_reservation_id = reservation.id AND settled.leg_ordinal = leg.ordinal AND settled.erc20_plan_leg_id = leg.id AND (settled.status::text = 'settled'::text OR settled.kind::text = 'gas_top_up'::text AND settled.status::text = 'operator_attention'::text AND (EXISTS ( SELECT 1
                           FROM evm_sweep_nonce_allocations allocation
                             JOIN evm_sweep_signed_transaction_intents intent ON intent.evm_sweep_nonce_allocation_id = allocation.id
                          WHERE allocation.evm_sweep_leg_execution_id = settled.id AND evm_nonce_consumed_elsewhere(allocation.blockchain_id, allocation.address, allocation.nonce, intent.tx_hash))))))
        UNION ALL
         SELECT allocation.blockchain_id,
            allocation.address,
            'sweep'::text AS owner_kind,
            execution.evm_sweep_item_id AS owner_id
           FROM evm_sweep_nonce_allocations allocation
             JOIN evm_sweep_leg_executions execution ON execution.id = allocation.evm_sweep_leg_execution_id AND execution.blockchain_id = allocation.blockchain_id
          WHERE allocation.status::text = ANY (ARRAY['allocated'::character varying::text, 'signed'::character varying::text, 'broadcast'::character varying::text, 'reconciliation_required'::character varying::text, 'operator_attention'::character varying::text])) lane;

-- What a sidecar holds is what a no-send proof, the rent posting or a validator reads; the rest was never read.
ALTER TABLE public.signed_transaction_intents
    DROP CONSTRAINT signed_transaction_intents_serializer_check,
    DROP CONSTRAINT signed_transaction_intents_signer_key_version_check,
    DROP COLUMN serializer,
    DROP COLUMN signer_key_version;

ALTER TABLE public.tron_transaction_intents
    DROP CONSTRAINT ck_tron_transaction_intents_window,
    DROP CONSTRAINT tron_transaction_intents_amount_sun_check,
    DROP CONSTRAINT tron_transaction_intents_check,
    DROP CONSTRAINT tron_transaction_intents_check1,
    DROP CONSTRAINT tron_transaction_intents_check2,
    DROP CONSTRAINT tron_transaction_intents_fee_limit_sun_check,
    DROP CONSTRAINT tron_transaction_intents_ref_block_bytes_check,
    DROP CONSTRAINT tron_transaction_intents_ref_block_hash_check,
    DROP CONSTRAINT tron_transaction_intents_ref_block_number_check,
    DROP CONSTRAINT tron_transaction_intents_source_address_check,
    DROP COLUMN ref_block_number,
    DROP COLUMN ref_block_bytes,
    DROP COLUMN ref_block_hash,
    DROP COLUMN transaction_timestamp,
    DROP COLUMN fee_limit_sun,
    DROP COLUMN source_address,
    DROP COLUMN destination_address,
    DROP COLUMN amount_sun,
    DROP COLUMN created_at,
    ADD CONSTRAINT tron_transaction_intents_contract_address_check
        CHECK (contract_address IS NULL OR contract_address ~ '^T[1-9A-HJ-NP-Za-km-z]{33}$');

CREATE OR REPLACE FUNCTION public.validate_new_tron_transaction_intent()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    intent_signed_at TIMESTAMPTZ;
    withdrawal_asset UUID;
    asset_standard TEXT;
    asset_contract TEXT;
    live_intent UUID;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.blockchain_id, intent.chain_asset_id,
           intent.signed_at
      INTO intent_protocol, intent_withdrawal, intent_blockchain, intent_asset,
           intent_signed_at
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Tron transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'tron' THEN
        RAISE EXCEPTION 'Tron transaction intent must describe a tron protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Tron transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;

    -- Tron takes an expiration at most a day past the transaction's time, which is its signing time.
    IF NEW.expiration > intent_signed_at + interval '24 hours' THEN
        RAISE EXCEPTION 'a Tron intent expires at most a day after it was signed'
            USING ERRCODE = '23514', CONSTRAINT = 'tron_intent_expires_within_a_day';
    END IF;

    -- A native transfer carries no contract; a token transfer must name the
    -- exact contract of the withdrawal's own asset. Sending a different token
    -- than the one reserved would move value the ledger never held.
    SELECT withdrawal.chain_asset_id INTO withdrawal_asset
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'Tron transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard, asset.identity ->> 'contract_address'
      INTO asset_standard, asset_contract
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Tron transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;
    IF asset_standard = 'native' THEN
        IF NEW.contract_address IS NOT NULL THEN
            RAISE EXCEPTION 'native Tron transfer must not name a contract'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'tron_trc20' THEN
        IF NEW.contract_address IS DISTINCT FROM asset_contract THEN
            RAISE EXCEPTION 'Tron token transfer must name its own asset contract'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'Tron withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- The single-send rule, and the reason this table exists. A previous intent
    -- blocks a new signing unless it is provably dead. Three arms, each closing
    -- a different way a second signed transaction could join the first on chain:
    --
    --   1. its inclusion window is still open, so a node could still accept it;
    --   2. a send is in flight right now, so its outcome is not yet observed;
    --   3. it already reached the chain, whatever a node replied at the time.
    --
    -- An ambiguous or even accepted send that expired without ever appearing is
    -- deliberately NOT blocking: expiration is Tron's definitive proof that a
    -- transaction can no longer be included, and refusing to re-sign after it
    -- would strand the withdrawal forever.
    SELECT previous.signed_transaction_intent_id
      INTO live_intent
      FROM public.tron_transaction_intents AS previous
      JOIN public.signed_transaction_intents AS previous_intent
        ON previous_intent.id = previous.signed_transaction_intent_id
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       AND previous.signed_transaction_intent_id <> NEW.signed_transaction_intent_id
       AND (
           previous.expiration > clock_timestamp() OR
           EXISTS (
               SELECT 1
                 FROM public.outbound_broadcast_attempts AS attempt
                WHERE attempt.signed_transaction_intent_id =
                      previous.signed_transaction_intent_id
                  AND attempt.status = 'started'
           ) OR
           EXISTS (
               SELECT 1
                 FROM public.chain_transactions AS landed
                WHERE landed.blockchain_id = previous_intent.blockchain_id
                  AND landed.tx_hash = previous_intent.tx_hash
                  AND landed.state <> 'reverted'
           )
       )
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'Tron withdrawal % already has a signed transaction that can still be included (%)',
            NEW.withdrawal_id, live_intent
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$function$;

ALTER TABLE public.xrpl_transaction_intents
    DROP CONSTRAINT ck_xrpl_transaction_intents_window,
    DROP CONSTRAINT xrpl_transaction_intents_signed_at_ledger_check,
    DROP CONSTRAINT xrpl_transaction_intents_destination_tag_check,
    DROP COLUMN signed_at_ledger,
    DROP COLUMN destination_tag,
    DROP COLUMN created_at;

-- The fee payer joins: a sweep's source signs the transfer while the treasury pays its fee.
ALTER TABLE public.solana_transaction_intents
    DROP CONSTRAINT ck_solana_transaction_intents_asset_shape,
    DROP CONSTRAINT solana_transaction_intents_amount_lamports_check,
    DROP CONSTRAINT solana_transaction_intents_check,
    DROP CONSTRAINT solana_transaction_intents_destination_token_account_check,
    DROP CONSTRAINT solana_transaction_intents_fee_lamports_check,
    DROP CONSTRAINT solana_transaction_intents_recent_blockhash_check,
    DROP CONSTRAINT solana_transaction_intents_source_address_check,
    DROP CONSTRAINT solana_transaction_intents_source_token_account_check,
    DROP CONSTRAINT solana_transaction_intents_token_amount_check,
    DROP COLUMN recent_blockhash,
    DROP COLUMN source_address,
    DROP COLUMN destination_address,
    DROP COLUMN amount_lamports,
    DROP COLUMN fee_lamports,
    DROP COLUMN token_amount,
    DROP COLUMN source_token_account,
    DROP COLUMN destination_token_account,
    DROP COLUMN created_at,
    ADD COLUMN fee_payer_address text,
    ADD CONSTRAINT ck_solana_transaction_intents_asset_shape
        CHECK ((token_mint IS NULL AND rent_lamports = 0) OR token_mint IS NOT NULL);

CREATE OR REPLACE FUNCTION public.validate_new_solana_transaction_intent()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    intent_protocol TEXT;
    intent_withdrawal UUID;
    intent_blockchain UUID;
    intent_asset UUID;
    withdrawal_asset UUID;
    asset_standard TEXT;
    asset_mint TEXT;
    live_intent UUID;
BEGIN
    SELECT intent.protocol, intent.withdrawal_id, intent.blockchain_id, intent.chain_asset_id
      INTO intent_protocol, intent_withdrawal, intent_blockchain, intent_asset
      FROM public.signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Solana transaction intent has no signed transaction intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'solana' THEN
        RAISE EXCEPTION 'Solana transaction intent must describe a solana protocol intent, got %',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_withdrawal IS DISTINCT FROM NEW.withdrawal_id OR
       intent_blockchain IS DISTINCT FROM NEW.blockchain_id THEN
        RAISE EXCEPTION 'Solana transaction intent scope differs from its signed intent'
            USING ERRCODE = '23514';
    END IF;

    SELECT withdrawal.chain_asset_id INTO withdrawal_asset
      FROM public.withdrawals AS withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id;
    IF NOT FOUND OR withdrawal_asset IS DISTINCT FROM intent_asset THEN
        RAISE EXCEPTION 'Solana transaction intent asset differs from its withdrawal'
            USING ERRCODE = '23514';
    END IF;
    SELECT asset.standard, asset.identity ->> 'mint'
      INTO asset_standard, asset_mint
      FROM public.chain_assets AS asset
     WHERE asset.id = withdrawal_asset
       AND asset.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'Solana transaction intent asset is missing'
            USING ERRCODE = '23503';
    END IF;

    -- The asset decides the shape, and the shape is not the signer's to choose.
    -- A native withdrawal signed as a token transfer would move a token the
    -- ledger is holding SOL against, and the reverse moves SOL against a token
    -- hold. Both settle, and both settle the wrong account.
    IF asset_standard = 'native' THEN
        IF NEW.token_mint IS NOT NULL THEN
            RAISE EXCEPTION 'a native Solana intent names no mint'
                USING ERRCODE = '23514';
        END IF;
    ELSIF asset_standard = 'solana_spl' THEN
        IF NEW.token_mint IS NULL THEN
            RAISE EXCEPTION 'an SPL Solana intent must carry its mint'
                USING ERRCODE = '23514';
        END IF;
        -- Compared EXACTLY. A mint is base58 and case significant, and the
        -- allowlisted identity is the only spelling the decoder will ever match,
        -- so an intent naming a different one describes a transfer this system
        -- would never see land.
        IF asset_mint IS NULL OR NEW.token_mint <> asset_mint THEN
            RAISE EXCEPTION
                'Solana intent mint % is not the withdrawal asset''s mint', NEW.token_mint
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'Solana withdrawals do not support asset standard %', asset_standard
            USING ERRCODE = '23514';
    END IF;

    -- The treasury pays the fee of every Solana send of ours, a sweep's too.
    IF NOT EXISTS (
        SELECT 1 FROM public.chain_signer_bindings AS signer
         WHERE signer.blockchain_id = NEW.blockchain_id AND signer.main_address = NEW.fee_payer_address) THEN
        RAISE EXCEPTION 'a Solana intent''s fee payer is its network''s treasury, not %',
            NEW.fee_payer_address
            USING ERRCODE = '23514', CONSTRAINT = 'solana_fee_payer_is_the_treasury';
    END IF;

    -- THE SINGLE-SEND RULE, and it is Tron's rather than EVM's.
    --
    -- Solana has no nonce. Two signings commit to different blockhashes and are
    -- two independently includable transactions — the cluster will happily accept
    -- both, and the withdrawal is paid twice. Nothing on chain prevents it, so
    -- this refusal is the only thing that does.
    --
    -- A second intent needs BOTH of the arms below to pass. The first is the
    -- CLOSED window: once the cluster's block height has passed the previous
    -- last_valid_block_height, its blockhash has aged out and no validator will
    -- ever accept it again, so re-signing is the only thing that can move the
    -- withdrawal — refusing after that would strand it forever.
    SELECT previous.signed_transaction_intent_id
      INTO live_intent
      FROM public.solana_transaction_intents AS previous
     WHERE previous.withdrawal_id = NEW.withdrawal_id
       -- Past the expiry by the 32 blocks the scanner may rewind, as the absence proof waits (version 146).
       AND previous.last_valid_block_height + 32 >= NEW.signed_at_block_height
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % whose blockhash is still valid; wait for block height %',
            NEW.withdrawal_id, live_intent, NEW.signed_at_block_height
            USING ERRCODE = '55000';
    END IF;

    -- AND the closed window is not, by itself, permission to sign again.
    --
    -- A window closes whether the transaction was included or not, and this
    -- database learns which only when ingestion reaches the block. An expired
    -- intent that is already ON CHAIN has been paid; signing a second one pays
    -- the withdrawal twice, and no expiry check can see that. The recovery
    -- worker holds the same rule, but it holds it in a query it could be
    -- changed to skip — this is the one place a second payment cannot get past.
    SELECT landed_intent.id
      INTO live_intent
      FROM public.signed_transaction_intents AS landed_intent
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = landed_intent.blockchain_id
       AND landed.tx_hash = landed_intent.tx_hash
     WHERE landed_intent.withdrawal_id = NEW.withdrawal_id
       AND landed_intent.protocol = 'solana'
       AND landed.state <> 'reverted'
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'withdrawal % already has signed intent % on chain; it cannot be signed again',
            NEW.withdrawal_id, live_intent
            USING ERRCODE = '55000';
    END IF;

    RETURN NEW;
END;
$function$;

-- The planner's latest answer for a deposit wallet's asset it did not sweep, and the sweep that answer came from.
CREATE TABLE public.sweep_verdicts (
    deposit_wallet_id uuid NOT NULL,
    chain_asset_id uuid NOT NULL,
    verdict character varying(32) NOT NULL,
    decided_at timestamp(6) with time zone DEFAULT CURRENT_TIMESTAMP NOT NULL,
    withdrawal_id uuid,
    CONSTRAINT sweep_verdicts_pkey PRIMARY KEY (deposit_wallet_id, chain_asset_id),
    CONSTRAINT sweep_verdicts_verdict_check CHECK (verdict IN (
        'zero_balance', 'below_threshold', 'token_refused', 'treasury_refuses', 'fee_payer_short', 'fee_above_cap')),
    CONSTRAINT sweep_verdicts_deposit_wallet_id_fkey FOREIGN KEY (deposit_wallet_id)
        REFERENCES public.deposit_wallets(id) ON DELETE RESTRICT,
    CONSTRAINT sweep_verdicts_chain_asset_id_fkey FOREIGN KEY (chain_asset_id)
        REFERENCES public.chain_assets(id) ON DELETE RESTRICT,
    CONSTRAINT sweep_verdicts_withdrawal_id_fkey FOREIGN KEY (withdrawal_id)
        REFERENCES public.withdrawals(id) ON DELETE RESTRICT
);

ALTER TABLE public.sweep_verdicts OWNER TO fiatless_schema_owner;

GRANT SELECT, INSERT, UPDATE, DELETE ON public.sweep_verdicts TO fiatless_runtime;

COMMIT;
