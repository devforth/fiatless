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

-- An internal move (a sweep or a gas top-up) posts from its effects, never from a settlement: only a payout waits for
-- one. Its landing waits instead on the 'sweep' role that makes its legs posted, as a consolidation's waits on its link.
CREATE OR REPLACE FUNCTION public.refresh_landings(transaction_ids uuid[])
RETURNS void
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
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
     WHERE EXISTS (SELECT 1
                     FROM (SELECT intent.blockchain_id FROM public.evm_sweep_signed_transaction_intents AS intent
                            WHERE intent.tx_hash = landed.tx_hash OFFSET 0) AS intent
                    WHERE intent.blockchain_id = landed.blockchain_id)
           AND NOT EXISTS (SELECT 1 FROM public.evm_sweep_transaction_links AS link
                            WHERE link.chain_transaction_id = landed.id)
        OR EXISTS (SELECT 1 FROM public.bitcoin_sweep_intents AS intent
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

-- An internal move's 'sweep' role takes its landing off the list; no other role is read, so a deposit's costs nothing.
CREATE FUNCTION public.settle_landings_of_roles()
RETURNS trigger
LANGUAGE plpgsql
SET search_path TO 'pg_catalog', 'public'
SET jit TO off
SET enable_seqscan TO off
AS $function$
DECLARE
    visible uuid[];
BEGIN
    SELECT array_agg(DISTINCT role.chain_transaction_id) INTO visible FROM inserted AS role WHERE role.role = 'sweep';
    IF visible IS NOT NULL THEN
        PERFORM public.refresh_landings(visible);
    END IF;
    RETURN NULL;
END;
$function$;

CREATE TRIGGER project_chain_transaction_roles_settle_landings
    AFTER INSERT ON public.project_chain_transaction_roles REFERENCING NEW TABLE AS inserted
    FOR EACH STATEMENT EXECUTE FUNCTION public.settle_landings_of_roles();

-- An internal move's reorg case freezes nothing: its postings are chain effects the rewind reverses, and its holds ended
-- when it settled.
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

-- The console's outflow view counts an internal move's legs as depositrecon's LedgerCounts does; their addresses are
-- spelled as effects spell them, by the function the console now may call.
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
	OR EXISTS (SELECT 1 FROM evm_sweep_transaction_links AS link
	             JOIN project_chain_transaction_roles AS visibility
	               ON visibility.chain_transaction_id = link.chain_transaction_id
	              AND visibility.blockchain_id = link.blockchain_id
	            WHERE link.chain_transaction_id = movement.chain_transaction_id
	              AND link.blockchain_id = movement.blockchain_id
	              AND btrim(movement.address) IN (link.source_address, link.destination_address))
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

GRANT EXECUTE ON FUNCTION public.effect_address_spelling(text, text) TO fiatless_admin;

-- The internal moves landed so far, on the lists their new rules keep (none had signed before this version).
ALTER TABLE public.unsettled_payout_landings DISABLE TRIGGER unsettled_payout_landings_follow_landings;
ALTER TABLE public.unlinked_sweep_landings DISABLE TRIGGER unlinked_sweep_landings_follow_landings;
SELECT public.refresh_landings(ARRAY(
    SELECT landed.id
      FROM public.signed_transaction_intents AS intent
      JOIN public.withdrawals AS moved ON moved.id = intent.withdrawal_id AND moved.kind <> 'payout'
      JOIN public.chain_transactions AS landed
        ON landed.blockchain_id = intent.blockchain_id AND landed.tx_hash = intent.tx_hash));
ALTER TABLE public.unlinked_sweep_landings ENABLE TRIGGER unlinked_sweep_landings_follow_landings;
ALTER TABLE public.unsettled_payout_landings ENABLE TRIGGER unsettled_payout_landings_follow_landings;

COMMIT;
