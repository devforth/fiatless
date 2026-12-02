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

-- The old sweep engine leaves the schema: its tables, their functions and triggers, and its arms in shared views and
-- functions. Held exclusively, sessions first as its writers locked them, so nothing moves between check and drop.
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
           public.evm_sweep_fee_settlements,
           public.evm_sweep_broadcast_attempts,
           public.evm_sweep_reconciliation_cases,
           public.evm_sweep_canonical_reorg_cases,
           public.evm_sweep_canonical_reorg_account_fences,
           public.tron_sweep_transaction_intents,
           public.solana_sweep_transaction_intents,
           public.xrpl_sweep_transaction_intents,
           public.xrpl_sweep_account_reserves
    IN ACCESS EXCLUSIVE MODE;

-- Migration 182's drain check again, and what only the old engine could still finish: a landing it never linked (its
-- treasury credit would never post) and an account its reorg froze. Bitcoin's landings and internal moves wait on.
DO $drained$
DECLARE
    live text[] := ARRAY[]::text[];
BEGIN
    IF EXISTS (SELECT 1 FROM public.evm_sweep_fee_reservations WHERE status = 'active') THEN
        live := live || 'evm_sweep_fee_reservations: a fee hold is active'::text;
    END IF;
    -- A permanent park counts as drained once it proves nothing can land: each byte it signed is on a nonce another
    -- transaction took, replaced or, as a reorged top-up's stays confirmed, proven taken at a confirmed block. Its hold
    -- and its nonce answer to the arms beside this one.
    IF EXISTS (SELECT 1 FROM public.evm_sweep_leg_executions AS leg
                WHERE leg.status NOT IN ('settled', 'failed', 'cancelled', 'expired_unsent')
                  AND NOT (leg.status = 'operator_attention' AND
                           leg.attention_reason_code IN ('plan_expired_unsigned', 'nonce_consumed_elsewhere',
                                                         'closed_by_operator') AND
                           NOT EXISTS (SELECT 1 FROM public.evm_sweep_signed_transaction_intents AS intent
                                         JOIN public.evm_sweep_nonce_allocations AS nonce
                                           ON nonce.id = intent.evm_sweep_nonce_allocation_id
                                        WHERE intent.evm_sweep_leg_execution_id = leg.id
                                          AND nonce.status <> 'replaced'
                                          AND NOT public.evm_nonce_consumed_elsewhere(
                                                  nonce.blockchain_id, nonce.address, nonce.nonce, intent.tx_hash)))) THEN
        live := live || 'evm_sweep_leg_executions: a leg is not terminal'::text;
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_nonce_allocations
                WHERE status IN ('allocated', 'signed', 'broadcast', 'reconciliation_required', 'operator_attention')) THEN
        live := live || 'evm_sweep_nonce_allocations: a nonce is live'::text;
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_reconciliation_cases WHERE status <> 'resolved') THEN
        live := live || 'evm_sweep_reconciliation_cases: a case is unresolved'::text;
    END IF;
    IF EXISTS (SELECT 1 FROM public.evm_sweep_canonical_reorg_cases WHERE status <> 'resolved') THEN
        live := live || 'evm_sweep_canonical_reorg_cases: a case is unresolved'::text;
    END IF;
    IF EXISTS (SELECT 1
                 FROM public.unlinked_sweep_landings AS waiting
                 JOIN public.chain_transactions AS landed ON landed.id = waiting.chain_transaction_id
                 JOIN public.evm_sweep_signed_transaction_intents AS intent
                   ON intent.blockchain_id = landed.blockchain_id AND intent.tx_hash = landed.tx_hash) THEN
        live := live || 'unlinked_sweep_landings: an old engine landing waits for its link'::text;
    END IF;
    IF EXISTS (SELECT 1 FROM public.project_asset_accounts
                WHERE status = 'frozen' AND status_reason_code = 'evm_sweep_canonical_reorg') THEN
        live := live || 'project_asset_accounts: an account is frozen for an old engine reorg'::text;
    END IF;
    IF cardinality(live) > 0 THEN
        RAISE EXCEPTION 'old_sweeps_not_drained: %', array_to_string(live, '; ')
            USING ERRCODE = '55000',
                  HINT = 'The old sweep engine left work this version cannot finish: see docs/runbooks/sweep-cutover.md '
                         'before migrating again.';
    END IF;
END;
$drained$;

-- The shared views without the old engine's arms; each keeps its columns, and every remaining row is a withdrawal's.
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
          WHERE allocation.status::text = ANY (ARRAY['allocated'::character varying::text, 'signed'::character varying::text, 'broadcast'::character varying::text, 'reconciliation_required'::character varying::text])) lane;

CREATE OR REPLACE VIEW public.active_evm_nonce_lanes AS
 SELECT allocation.nonce_state_id,
    allocation.blockchain_id,
    allocation.address,
    'withdrawal'::text AS owner_kind,
    allocation.withdrawal_id AS owner_id
   FROM evm_nonce_allocations allocation
  WHERE allocation.status::text = ANY (ARRAY['allocated'::character varying::text, 'signed'::character varying::text, 'broadcast'::character varying::text, 'reconciliation_required'::character varying::text]);

CREATE OR REPLACE VIEW public.active_project_asset_holds AS
 SELECT reservation.project_asset_account_id,
    reservation.blockchain_id,
    reservation.chain_asset_id,
    reservation.amount,
    reservation.raw_amount,
    'withdrawal'::text AS hold_kind,
    reservation.id AS hold_id,
    reservation.withdrawal_id AS owner_id,
    reservation.created_at
   FROM withdrawal_reservations reservation
  WHERE reservation.status::text = 'active'::text;

-- The credit door's uncounted spend, as depositrecon.LedgerCounts reads it without the old engine's links.
CREATE OR REPLACE VIEW public.deposit_gap_outflows AS
SELECT reading.id AS deposit_gap_id, credit.id AS credit_id, credit.credit_tx_hash,
       spend.tx_hash, spend.inclusion_position AS block_position, spend.block_time
  FROM (SELECT gap.id, gap.deposit_wallet_id, gap.chain_asset_id, gap.blockchain_id, gap.position AS to_position,
               gap.delta
          FROM public.deposit_gap_incidents AS gap WHERE gap.kind = 'ledger_above_chain') AS reading
  LEFT JOIN LATERAL (
        SELECT credit.id, credit.credit_tx_hash FROM public.deposit_gap_incidents AS credit
         WHERE credit.deposit_wallet_id = reading.deposit_wallet_id AND credit.chain_asset_id = reading.chain_asset_id
           AND credit.status = 'credited' AND credit.delta = -reading.delta
         ORDER BY credit.closed_at DESC, credit.id LIMIT 1) AS credit ON true
  LEFT JOIN LATERAL (
        SELECT landed.tx_hash, landed.inclusion_position, landed.block_time
          FROM (
	SELECT movement.chain_transaction_id FROM (
	SELECT effect.id, effect.amount, effect.wallet_id, effect.address, transaction.id AS chain_transaction_id,
	       transaction.blockchain_id, event.block_position < holder.history_floor_position AS before_floor
	  FROM public.deposit_wallets AS holder
	  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = holder.blockchain_id
	 CROSS JOIN LATERAL (
	       SELECT effect.id, effect.amount, effect.wallet_id, effect.address, effect.event_id, effect.blockchain_id,
	              effect.kind
	         FROM public.chain_effects AS effect
	        WHERE effect.chain_asset_id = reading.chain_asset_id
	          AND effect.address = CASE WHEN runtime.namespace = 'eip155' THEN lower(holder.address) ELSE holder.address END
	       OFFSET 0) AS effect
	 CROSS JOIN LATERAL (
	       SELECT event.chain_transaction_id, event.blockchain_id, event.status, event.finality, event.block_position
	         FROM public.chain_events AS event WHERE event.id = effect.event_id OFFSET 0) AS event
	 CROSS JOIN LATERAL (
	       SELECT transaction.id, transaction.blockchain_id, transaction.state
	         FROM public.chain_transactions AS transaction WHERE transaction.id = event.chain_transaction_id
	       OFFSET 0) AS transaction
	 WHERE holder.id = reading.deposit_wallet_id AND effect.blockchain_id = holder.blockchain_id
	   AND effect.kind IN ('balance_delta', 'fee') AND event.blockchain_id = effect.blockchain_id
	   AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
	   AND transaction.blockchain_id = event.blockchain_id AND transaction.state = 'confirmed'
	   AND event.block_position <= reading.to_position) AS movement
	 WHERE movement.amount < 0 AND movement.before_floor IS NOT TRUE AND NOT (movement.wallet_id IS NOT NULL
	OR EXISTS (SELECT 1 FROM project_asset_postings AS posting WHERE posting.chain_effect_id = movement.id)
	OR EXISTS (SELECT 1 FROM (SELECT public.effect_address_spelling(runtime.namespace, COALESCE(moved.source_address, signer.main_address))
	       AS source, public.effect_address_spelling(runtime.namespace, moved.destination_address) AS destination
	  FROM (SELECT landed.blockchain_id, landed.tx_hash FROM chain_transactions AS landed
	         WHERE landed.id = movement.chain_transaction_id OFFSET 0) AS landed
	 CROSS JOIN LATERAL (SELECT intent.withdrawal_id, intent.blockchain_id FROM signed_transaction_intents AS intent
	        WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
	 CROSS JOIN LATERAL (SELECT moved.blockchain_id, moved.kind, moved.source_address, moved.destination_address
	          FROM withdrawals AS moved WHERE moved.id = intent.withdrawal_id OFFSET 0) AS moved
	 CROSS JOIN LATERAL (SELECT signer.main_address FROM chain_signer_bindings AS signer
	        WHERE signer.blockchain_id = landed.blockchain_id OFFSET 0) AS signer
	  LEFT JOIN LATERAL (SELECT runtime.namespace FROM chain_runtime_identities AS runtime
	        WHERE runtime.blockchain_id = landed.blockchain_id OFFSET 0) AS runtime ON true
	 WHERE intent.blockchain_id = landed.blockchain_id AND moved.blockchain_id = landed.blockchain_id
	   AND moved.kind <> 'payout'
	 LIMIT 1) AS leg
	            WHERE btrim(movement.address) IN (leg.source, leg.destination)
	              AND EXISTS (SELECT 1 FROM project_chain_transaction_roles AS visibility
	                           WHERE visibility.chain_transaction_id = movement.chain_transaction_id
	                             AND visibility.blockchain_id = movement.blockchain_id)))
	OFFSET 0) AS uncounted
         CROSS JOIN LATERAL (
               SELECT spent.tx_hash, spent.inclusion_position, block.block_time
                 FROM public.chain_transactions AS spent
                 LEFT JOIN public.chain_blocks AS block ON block.id = spent.inclusion_block_id
                WHERE spent.id = uncounted.chain_transaction_id) AS landed
         ORDER BY landed.inclusion_position DESC, landed.tx_hash LIMIT 1) AS spend ON true;

-- The shared functions without the old engine's arms.
CREATE OR REPLACE FUNCTION public.refresh_landings(transaction_ids uuid[])
 RETURNS void
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
 SET jit TO 'off'
 SET enable_seqscan TO 'off'
AS $function$
BEGIN
    DELETE FROM public.unsettled_payout_landings AS waiting WHERE waiting.chain_transaction_id = ANY (transaction_ids);
    INSERT INTO public.unsettled_payout_landings (signed_transaction_intent_id, withdrawal_id, blockchain_id,
                                                  chain_transaction_id)
    SELECT intent.id, intent.withdrawal_id, landed.blockchain_id, landed.id
      FROM (SELECT DISTINCT touched.id FROM unnest(transaction_ids) AS touched (id)) AS touched
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id, landed.tx_hash
             FROM public.chain_transactions AS landed WHERE landed.id = touched.id
           OFFSET 0) AS landed
     -- By hash alone (migration 142's index), then the network: on statistics of a young table a probe by both keys
     -- was priced through the (network, signed bytes) index and read the network's every intent.
     CROSS JOIN LATERAL (
           SELECT intent.id, intent.withdrawal_id, intent.blockchain_id
             FROM public.signed_transaction_intents AS intent
            WHERE intent.tx_hash = landed.tx_hash
           OFFSET 0) AS intent
     CROSS JOIN LATERAL (
           SELECT signed.kind FROM public.withdrawals AS signed WHERE signed.id = intent.withdrawal_id
           OFFSET 0) AS signed
     WHERE intent.blockchain_id = landed.blockchain_id AND signed.kind = 'payout' AND NOT EXISTS (
           SELECT 1 FROM public.project_asset_postings AS settled
            WHERE settled.withdrawal_id = intent.withdrawal_id AND settled.source_type = 'withdrawal_settlement')
     ORDER BY 1
    ON CONFLICT (signed_transaction_intent_id) DO NOTHING;
    DELETE FROM public.unlinked_sweep_landings AS waiting WHERE waiting.chain_transaction_id = ANY (transaction_ids);
    INSERT INTO public.unlinked_sweep_landings (chain_transaction_id, blockchain_id)
    SELECT landed.id, landed.blockchain_id
      FROM (SELECT DISTINCT touched.id FROM unnest(transaction_ids) AS touched (id)) AS touched
     CROSS JOIN LATERAL (
           SELECT landed.id, landed.blockchain_id, landed.tx_hash
             FROM public.chain_transactions AS landed WHERE landed.id = touched.id
           OFFSET 0) AS landed
     WHERE EXISTS (SELECT 1 FROM public.bitcoin_sweep_intents AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id AND intent.txid = landed.tx_hash)
           AND NOT EXISTS (SELECT 1 FROM public.bitcoin_sweep_transaction_links AS link
                            WHERE link.chain_transaction_id = landed.id)
        OR EXISTS (SELECT 1
                     FROM (SELECT intent.withdrawal_id, intent.blockchain_id FROM public.signed_transaction_intents AS intent
                            WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
                    CROSS JOIN LATERAL (
                          SELECT moved.kind FROM public.withdrawals AS moved WHERE moved.id = intent.withdrawal_id
                          OFFSET 0) AS moved
                    WHERE intent.blockchain_id = landed.blockchain_id AND moved.kind <> 'payout')
           AND NOT EXISTS (SELECT 1 FROM public.project_chain_transaction_roles AS visible
                            WHERE visible.chain_transaction_id = landed.id AND visible.role = 'sweep')
     ORDER BY 1
    ON CONFLICT (chain_transaction_id) DO NOTHING;
END;
$function$;

CREATE OR REPLACE FUNCTION public.queue_landings_of_inserted_transactions()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
 SET jit TO 'off'
 SET enable_seqscan TO 'off'
AS $function$
DECLARE
    ours uuid[];
BEGIN
    SELECT array_agg(landed.id ORDER BY landed.id) INTO ours
      FROM inserted AS landed
     WHERE EXISTS (SELECT 1
                     FROM (SELECT intent.blockchain_id FROM public.signed_transaction_intents AS intent
                            WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id)
        OR EXISTS (SELECT 1 FROM public.bitcoin_sweep_intents AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id AND intent.txid = landed.tx_hash);
    IF ours IS NOT NULL THEN
        PERFORM public.refresh_landings(ours);
    END IF;
    RETURN NULL;
END;
$function$;

CREATE OR REPLACE FUNCTION public.guard_evm_nonce_gap_fill()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'a nonce gap fill is evidence and is never deleted'
            USING ERRCODE = '55000';
    END IF;
    IF TG_OP = 'UPDATE' THEN
        IF (NEW.id, NEW.blockchain_id, NEW.address, NEW.nonce, NEW.withdrawal_id, NEW.requested_by, NEW.reason,
            NEW.audit_event_id, NEW.created_at)
           IS DISTINCT FROM
           (OLD.id, OLD.blockchain_id, OLD.address, OLD.nonce, OLD.withdrawal_id, OLD.requested_by, OLD.reason,
            OLD.audit_event_id, OLD.created_at) OR
           (OLD.status <> 'requested' AND (NEW.tx_hash, NEW.signed_transaction_bytes, NEW.signed_at)
               IS DISTINCT FROM (OLD.tx_hash, OLD.signed_transaction_bytes, OLD.signed_at)) OR
           (OLD.status IN ('filled', 'refused') AND NEW IS DISTINCT FROM OLD) THEN
            RAISE EXCEPTION 'a nonce gap fill changes only its status, once signed never its bytes'
                USING ERRCODE = '55000';
        END IF;
        IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
            (OLD.status = 'requested' AND NEW.status IN ('signed', 'refused')) OR
            (OLD.status = 'signed' AND NEW.status = 'filled')) THEN
            RAISE EXCEPTION 'invalid nonce gap fill transition % -> %', OLD.status, NEW.status
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF (TG_OP = 'INSERT' OR (NEW.status = 'signed' AND OLD.status = 'requested')) AND (
        NOT EXISTS (
            SELECT 1
              FROM public.evm_nonce_allocations AS waiting
              JOIN public.signed_transaction_intents AS intent
                ON intent.evm_nonce_allocation_id = waiting.id AND intent.withdrawal_id = waiting.withdrawal_id
             WHERE waiting.withdrawal_id = NEW.withdrawal_id
               AND waiting.blockchain_id = NEW.blockchain_id
               AND waiting.address = NEW.address
               AND waiting.nonce > NEW.nonce
               AND waiting.status IN ('broadcast', 'reconciliation_required')) OR
        EXISTS (
            SELECT 1
              FROM public.evm_nonce_allocations AS ours
              JOIN public.signed_transaction_intents AS intent
                ON intent.evm_nonce_allocation_id = ours.id AND intent.withdrawal_id = ours.withdrawal_id
             WHERE ours.blockchain_id = NEW.blockchain_id AND ours.address = NEW.address
               AND ours.nonce = NEW.nonce)) THEN
        RAISE EXCEPTION 'a nonce gap fill takes only a nonce never signed by the gateway, below a waiting payout'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.refresh_unswept_deposit_credits(effect_ids uuid[])
 RETURNS void
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
 SET jit TO 'off'
 SET enable_seqscan TO 'off'
AS $function$
BEGIN
    DELETE FROM public.unswept_deposit_credits AS credit WHERE credit.chain_effect_id = ANY (effect_ids);
    INSERT INTO public.unswept_deposit_credits (
        chain_effect_id, chain_asset_id, deposit_wallet_id, confirmed_at, credited_at)
    SELECT credit.id, credit.chain_asset_id, deposit.id, chain_tx.confirmed_at, credit.created_at
      FROM unnest(effect_ids) AS owed(id)
     CROSS JOIN LATERAL (
           SELECT credit.id, credit.blockchain_id, credit.chain_asset_id, credit.wallet_id, credit.event_id,
                  credit.created_at
             FROM public.chain_effects AS credit
            WHERE credit.id = owed.id AND credit.wallet_id IS NOT NULL AND credit.kind = 'balance_delta'
              AND credit.amount > 0
           OFFSET 0) AS credit
     CROSS JOIN LATERAL (
           SELECT deposit.id FROM public.deposit_wallets AS deposit WHERE deposit.wallet_id = credit.wallet_id
           OFFSET 0) AS deposit
     -- Each by its key alone (OFFSET 0): stale statistics otherwise read every confirmed transaction of the network,
     -- or every event of it, once per credit.
     CROSS JOIN LATERAL (
           SELECT event.blockchain_id, event.chain_transaction_id, event.status, event.finality
             FROM public.chain_events AS event WHERE event.id = credit.event_id
           OFFSET 0) AS event
     CROSS JOIN LATERAL (
           SELECT chain_tx.blockchain_id, chain_tx.state, chain_tx.confirmed_at
             FROM public.chain_transactions AS chain_tx WHERE chain_tx.id = event.chain_transaction_id
           OFFSET 0) AS chain_tx
     WHERE event.blockchain_id = credit.blockchain_id
       AND event.status = 'canonical' AND event.finality IN ('confirmed', 'finalized')
       AND chain_tx.blockchain_id = event.blockchain_id AND chain_tx.state = 'confirmed'
       AND EXISTS (SELECT 1 FROM public.chain_sweep_policies AS policy WHERE policy.chain_asset_id = credit.chain_asset_id)
       -- The wallet's sweeps after the credit by their index alone: as an anti-join, a plan sized for thousands of
       -- credits read every sweep of every wallet once per credit.
       AND NOT EXISTS (
           SELECT 1
             FROM (SELECT sweep.status FROM public.withdrawals AS sweep
                    WHERE sweep.source_wallet_id = deposit.id AND sweep.chain_asset_id = credit.chain_asset_id
                      AND sweep.kind = 'sweep' AND sweep.created_at > chain_tx.confirmed_at
                   OFFSET 0) AS sweep
            WHERE sweep.status = 'confirmed')
       AND NOT EXISTS (
           SELECT 1 FROM public.sweep_verdicts AS verdict
            WHERE verdict.deposit_wallet_id = deposit.id AND verdict.chain_asset_id = credit.chain_asset_id
              AND verdict.verdict IN ('zero_balance', 'below_threshold') AND verdict.decided_at > chain_tx.confirmed_at)
    ON CONFLICT (chain_effect_id) DO NOTHING;
END;
$function$;

CREATE OR REPLACE FUNCTION public.reorg_case_fences_account(checked_account_id uuid)
 RETURNS boolean
 LANGUAGE sql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
    SELECT EXISTS (
        SELECT 1
          FROM public.outbound_canonical_reorg_account_fences AS fence
          JOIN public.outbound_canonical_reorg_cases AS owner ON owner.id = fence.case_id
         WHERE fence.project_asset_account_id = checked_account_id
           AND owner.status <> 'resolved'
    )
$function$;

CREATE OR REPLACE FUNCTION public.validate_new_outbound_canonical_reorg_account_fence()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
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
    IF NOT FOUND OR account_status <> 'frozen' OR account_reason IS DISTINCT FROM 'outbound_canonical_reorg' THEN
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
$function$;

CREATE OR REPLACE FUNCTION public.validate_outbound_canonical_reorg_account_state()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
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

    owned := public.reorg_case_fences_account(NEW.id);
    IF owned AND (current_status <> 'frozen' OR current_reason IS DISTINCT FROM 'outbound_canonical_reorg') THEN
        RAISE EXCEPTION 'account with an unresolved canonical reorg owner must remain fail-closed frozen'
            USING ERRCODE = '55000';
    END IF;
    IF current_status = 'frozen' AND current_reason = 'outbound_canonical_reorg' AND NOT owned THEN
        RAISE EXCEPTION 'canonical reorg account freeze requires an unresolved ownership link'
            USING ERRCODE = '23514';
    END IF;
    RETURN NULL;
END;
$function$;

CREATE OR REPLACE FUNCTION public.validate_outbound_canonical_reorg_case_fences()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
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

    IF current_status <> 'resolved' AND EXISTS (
        SELECT 1 FROM withdrawals withdrawal WHERE withdrawal.id = NEW.withdrawal_id AND withdrawal.kind = 'payout'
    ) THEN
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
           AND (account.status <> 'frozen' OR account.status_reason_code IS DISTINCT FROM 'outbound_canonical_reorg')
    ) THEN
        RAISE EXCEPTION 'canonical reorg case account ownership and frozen state diverged'
            USING ERRCODE = '55000';
    END IF;

    -- A freeze no open case owns would stop the network for good.
    IF current_status = 'resolved' AND EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN project_asset_accounts account ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND account.status = 'frozen'
           AND account.status_reason_code = 'outbound_canonical_reorg'
           AND NOT public.reorg_case_fences_account(fence.project_asset_account_id)
    ) THEN
        RAISE EXCEPTION 'a resolved canonical reorg case must thaw the accounts only it froze'
            USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$function$;

CREATE OR REPLACE FUNCTION public.protect_outbound_canonical_reorg_case()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    expected_compensations BIGINT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound canonical reorg cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.chain_transaction_id IS DISTINCT FROM OLD.chain_transaction_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
       NEW.former_withdrawal_status IS DISTINCT FROM OLD.former_withdrawal_status OR
       NEW.former_transaction_state IS DISTINCT FROM OLD.former_transaction_state OR
       NEW.former_inclusion_block_id IS DISTINCT FROM OLD.former_inclusion_block_id OR
       NEW.former_inclusion_position IS DISTINCT FROM OLD.former_inclusion_position OR
       NEW.former_inclusion_block_hash IS DISTINCT FROM OLD.former_inclusion_block_hash OR
       NEW.audit_event_id IS DISTINCT FROM OLD.audit_event_id OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbound canonical reorg identity and evidence are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'resolved' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'resolved outbound canonical reorg cases are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'canonical reorg case updates require a lifecycle transition'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'open' AND NEW.status = 'reappeared') OR
        (OLD.status = 'reappeared' AND NEW.status = 'resolved') OR
        (OLD.status = 'open' AND NEW.status = 'resolved' AND NEW.superseded_reason_code IS NOT NULL)
    ) THEN
        RAISE EXCEPTION 'invalid outbound canonical reorg status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'open' AND NEW.status = 'reappeared' AND NOT EXISTS (
        SELECT 1
          FROM chain_transactions transaction
          JOIN chain_blocks block
            ON block.id = transaction.inclusion_block_id
           AND block.blockchain_id = transaction.blockchain_id
           AND block.block_hash = transaction.inclusion_block_hash
         WHERE transaction.id = NEW.chain_transaction_id
           AND transaction.blockchain_id = NEW.blockchain_id
           AND transaction.tx_hash = NEW.tx_hash
           AND transaction.state = 'confirmed'
           AND transaction.succeeded IS NOT NULL
           AND block.status = 'canonical'
           AND EXISTS (
               SELECT 1
                 FROM chain_events event
                WHERE event.chain_transaction_id = transaction.id
                  AND event.blockchain_id = transaction.blockchain_id
                  AND event.block_id = block.id
                  AND event.block_hash = block.block_hash
                  AND event.status = 'canonical'
           )
    ) THEN
        RAISE EXCEPTION 'canonical reappearance requires the exact confirmed transaction and canonical inclusion'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'reappeared' AND NEW.status = 'resolved' THEN
        -- Counted, not assumed. Two is what a native transfer settles; an SPL
        -- payment that opened a token account settles three, and a failed one
        -- settles only its fee. The roots are immutable and there is one set per
        -- withdrawal, so this is the exact number of debits to undo and redo.
        SELECT count(*) INTO expected_compensations
          FROM project_asset_postings root
         WHERE root.withdrawal_id = NEW.withdrawal_id
           AND root.source_type = 'withdrawal_settlement'
           AND (NEW.former_withdrawal_status <> 'failed' OR root.role = 'network_fee');
        IF (
            (
                SELECT count(*)
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'orphan_reversal'
            ) <> expected_compensations OR
            (
                SELECT count(*)
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'reappearance_redebit'
            ) <> expected_compensations OR
            EXISTS (
                SELECT 1
                  FROM outbound_canonical_reorg_posting_links orphan_link
                 WHERE orphan_link.case_id = NEW.id
                   AND orphan_link.role = 'orphan_reversal'
                   AND NOT EXISTS (
                       SELECT 1
                         FROM outbound_canonical_reorg_posting_links redebit_link
                         JOIN project_asset_postings redebit
                           ON redebit.id = redebit_link.posting_id
                        WHERE redebit_link.case_id = NEW.id
                          AND redebit_link.role = 'reappearance_redebit'
                          AND redebit.reverses_posting_id = orphan_link.posting_id
                   )
            )
        ) THEN
            RAISE EXCEPTION 'canonical reorg resolution requires complete append-only compensation evidence'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.former_withdrawal_status IN ('confirmed', 'failed') AND NOT EXISTS (
            SELECT 1
              FROM withdrawals withdrawal
              JOIN chain_transactions transaction
                ON transaction.id = NEW.chain_transaction_id
               AND transaction.blockchain_id = NEW.blockchain_id
             WHERE withdrawal.id = NEW.withdrawal_id
               AND withdrawal.status = CASE WHEN public.withdrawal_transaction_outcome(NEW.withdrawal_id, transaction.id)
                                            THEN 'confirmed' ELSE 'failed' END
        ) THEN
            RAISE EXCEPTION 'a settled payout''s reorg case resolves only once the payout carries its transaction''s outcome'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    -- Superseded. A settled payout's reversal credits would turn spendable while its bytes can still land.
    IF OLD.status = 'open' AND NEW.status = 'resolved' THEN
        IF NEW.former_withdrawal_status IN ('confirmed', 'failed') AND EXISTS (
            SELECT 1
              FROM chain_transactions transaction
             WHERE transaction.id = NEW.chain_transaction_id
               AND transaction.blockchain_id = NEW.blockchain_id
               AND transaction.state <> 'reverted'
               AND public.withdrawal_transaction_outcome(NEW.withdrawal_id, transaction.id)
                   <> (NEW.former_withdrawal_status = 'confirmed')
        ) THEN
            -- Its bytes landed the other way and can land no more: the payout keeps what it settled.
            IF EXISTS (
                SELECT 1
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'orphan_reversal'
                   AND NOT EXISTS (
                       SELECT 1
                         FROM project_asset_postings redebit
                        WHERE redebit.reverses_posting_id = link.posting_id
                   )
            ) THEN
                RAISE EXCEPTION 'a settled payout''s case ends by hand only once its reversed settlement is re-debited'
                    USING ERRCODE = '23514';
            END IF;
        ELSE
            -- A settled Tron payout's case also ends once its bytes can land no more and it is failed: its
            -- reversals stand.
            IF NEW.former_withdrawal_status NOT IN ('broadcast', 'confirming') AND NOT (
                public.tron_signed_send_is_provably_absent(NEW.withdrawal_id, NEW.blockchain_id) AND EXISTS (
                    SELECT 1 FROM withdrawals AS withdrawal
                     WHERE withdrawal.id = NEW.withdrawal_id AND withdrawal.status = 'failed')) THEN
                RAISE EXCEPTION 'a settled payout''s reorg case ends only when its transaction confirms again'
                    USING ERRCODE = '23514';
            END IF;
            IF NOT EXISTS (
                SELECT 1
                  FROM chain_transactions transaction
                 WHERE transaction.id = NEW.chain_transaction_id
                   AND transaction.blockchain_id = NEW.blockchain_id
                   AND transaction.state = 'reverted'
            ) THEN
                RAISE EXCEPTION 'a reorg case whose transaction is back on chain ends by its reappearance'
                    USING ERRCODE = '23514';
            END IF;
            -- While the nonce is free the exact bytes can still land; EVM settlement would trip over them.
            IF EXISTS (
                SELECT 1
                  FROM signed_transaction_intents intent
                  JOIN evm_nonce_allocations allocation ON allocation.id = intent.evm_nonce_allocation_id
                 WHERE intent.id = NEW.signed_transaction_intent_id
                   AND allocation.status <> 'replaced'
            ) THEN
                RAISE EXCEPTION 'an EVM reorg case is superseded only once its nonce is proven taken'
                    USING ERRCODE = '23514';
            END IF;
        END IF;
    END IF;
    IF OLD.reappeared_at IS NOT NULL AND NEW.reappeared_at IS DISTINCT FROM OLD.reappeared_at THEN
        RAISE EXCEPTION 'canonical reappearance evidence is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'canonical reorg update time cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

CREATE OR REPLACE FUNCTION public.validate_new_outbound_canonical_reorg_case()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    withdrawal_status VARCHAR(16);
    withdrawal_transaction_id UUID;
    withdrawal_tx_hash TEXT;
    transaction_hash TEXT;
    transaction_state VARCHAR(16);
    intent_protocol VARCHAR(16);
    intent_tx_hash TEXT;
    block_position BIGINT;
    block_hash TEXT;
    expected_generation BIGINT;
    duplicate_case outbound_canonical_reorg_cases%ROWTYPE;
BEGIN
    IF NEW.status <> 'open' OR NEW.reappeared_at IS NOT NULL OR NEW.resolved_at IS NOT NULL THEN
        RAISE EXCEPTION 'new outbound canonical reorg case must start open'
            USING ERRCODE = '23514';
    END IF;

    SELECT withdrawal.status, withdrawal.chain_transaction_id, withdrawal.tx_hash
      INTO withdrawal_status, withdrawal_transaction_id, withdrawal_tx_hash
      FROM withdrawals withdrawal
     WHERE withdrawal.id = NEW.withdrawal_id
       AND withdrawal.blockchain_id = NEW.blockchain_id
       AND withdrawal.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR withdrawal_status IS DISTINCT FROM NEW.former_withdrawal_status OR
       withdrawal_tx_hash IS DISTINCT FROM NEW.tx_hash OR NOT (
           withdrawal_transaction_id IS NOT DISTINCT FROM NEW.chain_transaction_id OR
           (NEW.former_withdrawal_status = 'broadcast' AND withdrawal_transaction_id IS NULL)
       ) THEN
        RAISE EXCEPTION 'canonical reorg case must preserve the exact linked withdrawal evidence'
            USING ERRCODE = '23514';
    END IF;

    SELECT transaction.tx_hash, transaction.state
      INTO transaction_hash, transaction_state
      FROM chain_transactions transaction
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR transaction_hash IS DISTINCT FROM NEW.tx_hash OR transaction_state <> 'reverted' THEN
        RAISE EXCEPTION 'canonical reorg case requires its exact reverted chain transaction'
            USING ERRCODE = '23514';
    END IF;

    -- The protocol is read for the message alone: an EVM case reads its nonce through this intent.
    SELECT intent.protocol, intent.tx_hash
      INTO intent_protocol, intent_tx_hash
      FROM signed_transaction_intents intent
     WHERE intent.id = NEW.signed_transaction_intent_id
       AND intent.withdrawal_id = NEW.withdrawal_id
       AND intent.blockchain_id = NEW.blockchain_id
       AND intent.chain_asset_id = NEW.chain_asset_id;
    IF NOT FOUND OR intent_tx_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION
            'canonical reorg case requires the exact signed % intent',
            COALESCE(intent_protocol, 'unknown')
            USING ERRCODE = '23514';
    END IF;

    SELECT block.position, block.block_hash
      INTO block_position, block_hash
      FROM chain_blocks block
     WHERE block.id = NEW.former_inclusion_block_id
       AND block.blockchain_id = NEW.blockchain_id
       AND block.status IN ('canonical', 'orphaned');
    IF NOT FOUND OR block_position IS DISTINCT FROM NEW.former_inclusion_position OR
       block_hash IS DISTINCT FROM NEW.former_inclusion_block_hash THEN
        RAISE EXCEPTION 'canonical reorg former inclusion coordinates do not match the retained block'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.audit_event_id IS NOT NULL THEN
        PERFORM 1
          FROM audit_events audit
         WHERE audit.id = NEW.audit_event_id;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'canonical reorg audit event does not exist'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    SELECT * INTO duplicate_case
      FROM outbound_canonical_reorg_cases existing
     WHERE existing.withdrawal_id = NEW.withdrawal_id
       AND existing.generation = NEW.generation;
    IF FOUND THEN
        IF duplicate_case.blockchain_id IS DISTINCT FROM NEW.blockchain_id OR
           duplicate_case.chain_asset_id IS DISTINCT FROM NEW.chain_asset_id OR
           duplicate_case.chain_transaction_id IS DISTINCT FROM NEW.chain_transaction_id OR
           duplicate_case.signed_transaction_intent_id IS DISTINCT FROM NEW.signed_transaction_intent_id OR
           duplicate_case.generation IS DISTINCT FROM NEW.generation OR
           duplicate_case.tx_hash IS DISTINCT FROM NEW.tx_hash OR
           duplicate_case.former_withdrawal_status IS DISTINCT FROM NEW.former_withdrawal_status OR
           duplicate_case.former_transaction_state IS DISTINCT FROM NEW.former_transaction_state OR
           duplicate_case.former_inclusion_block_id IS DISTINCT FROM NEW.former_inclusion_block_id OR
           duplicate_case.former_inclusion_position IS DISTINCT FROM NEW.former_inclusion_position THEN
            RAISE EXCEPTION 'canonical reorg generation replay conflicts with different evidence'
                USING ERRCODE = '23505';
        END IF;
        RETURN NEW;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_cases existing
         WHERE existing.withdrawal_id = NEW.withdrawal_id
           AND existing.status <> 'resolved'
    ) THEN
        RAISE EXCEPTION 'withdrawal already has an unresolved canonical reorg case'
            USING ERRCODE = '55000';
    END IF;

    SELECT COALESCE(MAX(existing.generation), 0) + 1
      INTO expected_generation
      FROM outbound_canonical_reorg_cases existing
     WHERE existing.withdrawal_id = NEW.withdrawal_id;
    IF NEW.generation IS DISTINCT FROM expected_generation THEN
        RAISE EXCEPTION 'canonical reorg generation must increment exactly once'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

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

CREATE OR REPLACE FUNCTION public.validate_evm_nonce_state_network()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF NOT EXISTS (
        SELECT 1
          FROM public.chain_runtime_identities AS identity
         WHERE identity.blockchain_id = NEW.blockchain_id
           AND identity.namespace = 'eip155'
    ) THEN
        RAISE EXCEPTION 'account nonce state requires an EVM network'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

-- Only the old engine's leg rows needed the cross-family guard; allocate_evm_account_nonce checks the identity.
DROP TRIGGER evm_nonce_allocations_cross_family_guard ON public.evm_nonce_allocations;

DROP TABLE public.evm_sweep_sessions,
           public.evm_sweep_items,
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
           public.evm_sweep_fee_settlements,
           public.evm_sweep_broadcast_attempts,
           public.evm_sweep_reconciliation_cases,
           public.evm_sweep_canonical_reorg_cases,
           public.evm_sweep_canonical_reorg_account_fences,
           public.tron_sweep_transaction_intents,
           public.solana_sweep_transaction_intents,
           public.xrpl_sweep_transaction_intents,
           public.xrpl_sweep_account_reserves;

DROP FUNCTION public.allocate_evm_sweep_account_nonce();
DROP FUNCTION public.assert_evm_sweep_broadcast_state_consistency(uuid);
DROP FUNCTION public.assert_evm_sweep_execution_parent_consistency(uuid);
DROP FUNCTION public.assert_evm_sweep_item_execution_parent_consistency(uuid,uuid);
DROP FUNCTION public.assert_evm_sweep_item_reservation_consistency(uuid,uuid);
DROP FUNCTION public.assert_evm_sweep_reservation_consistency(uuid);
DROP FUNCTION public.assert_sweep_chain_identity_pairing();
DROP FUNCTION public.check_evm_sweep_broadcast_state_consistency();
DROP FUNCTION public.check_evm_sweep_execution_parent_consistency();
DROP FUNCTION public.check_evm_sweep_reservation_consistency();
DROP FUNCTION public.enforce_xrpl_sweep_native_plan_reserve();
DROP FUNCTION public.evm_nonce_consumed_elsewhere(uuid,text,numeric,text);
DROP FUNCTION public.guard_evm_outbound_nonce_family();
DROP FUNCTION public.protect_evm_sweep_broadcast_attempt();
DROP FUNCTION public.protect_evm_sweep_canonical_reorg_case();
DROP FUNCTION public.protect_evm_sweep_fee_reservation();
DROP FUNCTION public.protect_evm_sweep_fee_settlement();
DROP FUNCTION public.protect_evm_sweep_item_pre_sign_lifecycle();
DROP FUNCTION public.protect_evm_sweep_leg_execution();
DROP FUNCTION public.protect_evm_sweep_nonce_allocation();
DROP FUNCTION public.protect_evm_sweep_reconciliation_case();
DROP FUNCTION public.protect_evm_sweep_session_pre_sign_lifecycle();
DROP FUNCTION public.queue_landings_of_sweep_intents();
DROP FUNCTION public.reject_xrpl_sweep_account_reserve_mutation();
DROP FUNCTION public.settle_credits_of_changed_sweep_item();
DROP FUNCTION public.settle_credits_of_changed_sweep_leg();
DROP FUNCTION public.sweep_item_handles_credits(uuid);
DROP FUNCTION public.tron_sweep_expiration_has_passed(uuid);
DROP FUNCTION public.validate_evm_sweep_canonical_reorg_case_fences();
DROP FUNCTION public.validate_new_evm_sweep_broadcast_attempt();
DROP FUNCTION public.validate_new_evm_sweep_canonical_reorg_account_fence();
DROP FUNCTION public.validate_new_evm_sweep_canonical_reorg_case();
DROP FUNCTION public.validate_new_evm_sweep_fee_reservation();
DROP FUNCTION public.validate_new_evm_sweep_leg_execution();
DROP FUNCTION public.validate_new_evm_sweep_reconciliation_case();
DROP FUNCTION public.validate_new_evm_sweep_signed_intent();
DROP FUNCTION public.validate_new_evm_sweep_transaction_link();
DROP FUNCTION public.validate_new_solana_sweep_transaction_intent();
DROP FUNCTION public.validate_new_tron_sweep_transaction_intent();
DROP FUNCTION public.validate_new_xrpl_sweep_account_reserve();
DROP FUNCTION public.validate_new_xrpl_sweep_transaction_intent();

-- The account-chain nonce ceremony's rows: only the old engine wrote a nonce state at a non-EVM address.
ALTER TABLE public.evm_account_nonce_states DISABLE TRIGGER evm_account_nonce_states_identity_guard;
DELETE FROM public.evm_account_nonce_states WHERE address !~ '^0x';
ALTER TABLE public.evm_account_nonce_states ENABLE TRIGGER evm_account_nonce_states_identity_guard;

-- Written and never read; the cursor keeps next_nonce and version.
ALTER TABLE public.evm_account_nonce_states
    DROP CONSTRAINT ck_evm_account_nonce_states_observed,
    DROP CONSTRAINT evm_account_nonce_states_observed_block_position_check,
    DROP CONSTRAINT evm_account_nonce_states_metadata_check,
    DROP CONSTRAINT ck_evm_account_nonce_states_address,
    DROP COLUMN observed_pending_nonce,
    DROP COLUMN observed_at,
    DROP COLUMN observed_block_position,
    DROP COLUMN metadata,
    ADD CONSTRAINT ck_evm_account_nonce_states_address CHECK (
        address ~ '^0x[0-9a-f]{40}$' AND address <> '0x0000000000000000000000000000000000000000');

-- A constant and a copy of updated_at; protect_evm_nonce_allocation keeps a confirmed or replaced row frozen.
ALTER TABLE public.evm_nonce_allocations
    DROP CONSTRAINT evm_nonce_allocations_metadata_check,
    DROP CONSTRAINT evm_nonce_allocations_check2,
    DROP CONSTRAINT ck_evm_nonce_allocations_lifecycle,
    DROP COLUMN metadata,
    DROP COLUMN terminal_at,
    ADD CONSTRAINT ck_evm_nonce_allocations_lifecycle CHECK (
        (status = 'allocated' AND signed_at IS NULL AND broadcast_at IS NULL) OR
        (status = 'signed' AND signed_at IS NOT NULL AND broadcast_at IS NULL) OR
        (status IN ('broadcast', 'reconciliation_required') AND signed_at IS NOT NULL) OR
        (status = 'confirmed' AND signed_at IS NOT NULL AND broadcast_at IS NOT NULL) OR
        (status = 'replaced' AND signed_at IS NOT NULL));

-- A payout's reorg case: no writer of operator_attention, a constant reason, an audit pointer nothing reads, the
-- detection time created_at already holds, and the nonce its signed intent names.
DROP INDEX public.idx_outbound_canonical_reorg_cases_open;
ALTER TABLE public.outbound_canonical_reorg_cases
    DROP CONSTRAINT ck_outbound_canonical_reorg_case_lifecycle,
    DROP CONSTRAINT outbound_canonical_reorg_cases_status_check,
    DROP CONSTRAINT outbound_canonical_reorg_cases_check,
    DROP CONSTRAINT outbound_canonical_reorg_cases_check1,
    DROP CONSTRAINT outbound_canonical_reorg_cases_check2,
    DROP CONSTRAINT outbound_canonical_reorg_cases_check3,
    DROP CONSTRAINT outbound_canonical_reorg_cases_reason_code_check,
    DROP CONSTRAINT outbound_canonical_reorg_cases_superseded_audit_event_id_fkey,
    DROP CONSTRAINT fk_outbound_canonical_reorg_case_nonce,
    DROP COLUMN operator_attention_at,
    DROP COLUMN reason_code,
    DROP COLUMN superseded_audit_event_id,
    DROP COLUMN detected_at,
    DROP COLUMN evm_nonce_allocation_id,
    ADD CONSTRAINT outbound_canonical_reorg_cases_status_check CHECK (status IN ('open', 'reappeared', 'resolved')),
    ADD CONSTRAINT ck_outbound_canonical_reorg_case_lifecycle CHECK (
        (superseded_reason_code IS NULL AND (
            (status = 'open' AND reappeared_at IS NULL AND resolved_at IS NULL) OR
            (status = 'reappeared' AND reappeared_at IS NOT NULL AND resolved_at IS NULL) OR
            (status = 'resolved' AND resolved_at IS NOT NULL AND reappeared_at IS NOT NULL))) OR
        (status = 'resolved' AND resolved_at IS NOT NULL AND reappeared_at IS NULL AND
         superseded_reason_code IS NOT NULL AND superseded_reason_code ~ '^[a-z][a-z0-9_]*$'));
CREATE INDEX idx_outbound_canonical_reorg_cases_open ON public.outbound_canonical_reorg_cases
    USING btree (status, created_at, id) WHERE status <> 'resolved';

-- A set-aside item waits for an operator exactly while quarantined_at is set; the old engine's reconciliation cases are
-- gone with their lane.
DELETE FROM public.lane_item_quarantine WHERE lane = 'sweep_reconciliation';
DROP INDEX public.idx_lane_item_quarantine_cases;
ALTER TABLE public.lane_item_quarantine
    DROP CONSTRAINT ck_lane_item_quarantine_lane,
    DROP CONSTRAINT ck_lane_item_quarantine_attention,
    DROP CONSTRAINT ck_lane_item_quarantine_status,
    DROP CONSTRAINT ck_lane_item_quarantine_times,
    DROP COLUMN status,
    DROP COLUMN last_failed_at,
    ADD CONSTRAINT ck_lane_item_quarantine_lane CHECK (
        lane IN ('payout', 'reconciliation', 'sweep_planning', 'sweep_item', 'history')),
    ADD CONSTRAINT ck_lane_item_quarantine_times CHECK (quarantined_at IS NULL OR quarantined_at >= first_failed_at);
CREATE INDEX idx_lane_item_quarantine_cases ON public.lane_item_quarantine USING btree (quarantined_at, id)
    WHERE quarantined_at IS NOT NULL;

-- Never written by the planner, and a refusal's verdict needs no pointer to its sweep.
ALTER TABLE public.sweep_verdicts
    DROP CONSTRAINT sweep_verdicts_withdrawal_id_fkey,
    DROP COLUMN withdrawal_id;

-- Every payout names the merchant's reference: one from before the API required it takes its own id. The two guards
-- that refuse any change to a payout's identity or to a terminal payout are held for this one statement, and so is
-- the deferred outbox trigger: a reference is no lifecycle event, and a pending one would refuse the ALTERs below.
ALTER TABLE public.withdrawals
    DISABLE TRIGGER withdrawals_external_id_guard,
    DISABLE TRIGGER withdrawals_identity_lifecycle_guard,
    DISABLE TRIGGER withdrawals_lifecycle_outbox;
UPDATE public.withdrawals SET external_id = 'legacy:' || id::text WHERE kind = 'payout' AND external_id IS NULL;
ALTER TABLE public.withdrawals
    ENABLE TRIGGER withdrawals_external_id_guard,
    ENABLE TRIGGER withdrawals_identity_lifecycle_guard,
    ENABLE TRIGGER withdrawals_lifecycle_outbox;
ALTER TABLE public.withdrawals
    ADD CONSTRAINT ck_withdrawals_payout_external_id CHECK (kind <> 'payout' OR external_id IS NOT NULL);

COMMIT;
