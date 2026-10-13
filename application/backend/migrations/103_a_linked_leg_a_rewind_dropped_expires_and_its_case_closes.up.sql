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

-- A leg settlement linked and a rewind then dropped expires unsent: a link to a reverted transaction claims nothing.
CREATE OR REPLACE FUNCTION public.assert_evm_sweep_broadcast_state_consistency(checked_execution_id uuid) RETURNS void
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    execution_status TEXT;
    intent_id UUID;
    allocation_status TEXT;
    initial_attempt_status TEXT;
    case_id UUID;
    case_status TEXT;
    case_fence BIGINT;
    -- Named distinctly from evm_sweep_reconciliation_cases.resolution_code so
    -- plpgsql cannot resolve the SELECT list ambiguously (SQLSTATE 42702).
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
     WHERE signed_transaction_intent_id = intent_id
       AND broadcast_attempt_id IS NOT NULL;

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
    ELSIF execution_status = 'expired_unsent' AND
          allocation_status = 'expired_unsent' THEN
        -- The leg guard already proved the expiration passed with the bytes
        -- off-chain. What this barrier adds is that the evidence trail is
        -- consistent at commit: nothing in flight, and no settlement claim.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'an expired-unsent sweep execution cannot retain a started attempt'
                USING ERRCODE = '23514';
        END IF;
        -- A link to a transaction a rewind reverted claims nothing: the leg guard proved those bytes off the chain.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_transaction_links AS link
              JOIN public.chain_transactions AS linked
                ON linked.id = link.chain_transaction_id
               AND linked.blockchain_id = link.blockchain_id
             WHERE link.evm_sweep_leg_execution_id = checked_execution_id
               AND linked.state <> 'reverted'
        ) THEN
            RAISE EXCEPTION 'an expired-unsent sweep execution cannot carry a canonical transaction link'
                USING ERRCODE = '23514';
        END IF;
        -- Bytes that can never land leave nothing to reconcile: the exit closes the leg's case with it.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_reconciliation_cases AS reconciliation
             WHERE reconciliation.evm_sweep_leg_execution_id = checked_execution_id
               AND reconciliation.status <> 'resolved'
        ) THEN
            RAISE EXCEPTION 'an expired-unsent sweep execution cannot keep an open reconciliation case'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        RAISE EXCEPTION 'EVM sweep execution, nonce allocation, attempt, and reconciliation states are split'
            USING ERRCODE = '23514';
    END IF;
END;
$$;

-- A leg the expiry exit parked on any refusal, not only a refused proof, expires once the database admits it.
CREATE OR REPLACE FUNCTION public.protect_evm_sweep_leg_execution()
 RETURNS trigger
 LANGUAGE plpgsql
 SET search_path TO 'pg_catalog', 'public'
AS $function$
DECLARE
    has_nonce_allocation BOOLEAN;
    has_signed_intent BOOLEAN;
    expired_intent_id UUID;
    expired_intent_hash TEXT;
    intent_expiration TIMESTAMPTZ;
    allocated_nonce NUMERIC;
    has_open_reorg_case BOOLEAN;
    rejected_before_send BOOLEAN := FALSE;
    xrpl_last_ledger BIGINT;
    solana_horizon BIGINT;
    observed_height BIGINT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep leg executions cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.evm_sweep_item_id IS DISTINCT FROM OLD.evm_sweep_item_id OR
       NEW.session_id IS DISTINCT FROM OLD.session_id OR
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
    IF OLD.status IN (
           'failed','operator_attention','cancelled','expired_unsent'
       ) AND
       NEW IS DISTINCT FROM OLD AND NOT (
           -- Parked by the expiry exit on a refused proof or exit: it may still expire, under the proof below.
           OLD.status = 'operator_attention' AND
           OLD.attention_reason_code IN ('expiry_proof_refused', 'expiry_exit_refused') AND
           NEW.status = 'expired_unsent'
       ) THEN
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
           AND allocation.nonce IS NOT NULL
    ) INTO has_nonce_allocation;
    SELECT EXISTS (
        SELECT 1
          FROM public.evm_sweep_signed_transaction_intents AS intent
         WHERE intent.evm_sweep_leg_execution_id = OLD.id
    ) INTO has_signed_intent;
    IF (has_nonce_allocation OR has_signed_intent) AND
       OLD.status = 'signing' AND (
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
        RAISE EXCEPTION 'committed sweep execution cannot be reclaimed, failed, or cancelled'
            USING ERRCODE = '55000';
    END IF;
    -- ── The no-send proof ──────────────────────────────────────────────
    --
    -- expired_unsent is the only terminal a committed execution may reach, and
    -- it exists for exactly one reason: on a protocol whose signed bytes carry
    -- an expiration, the passing of that expiration without inclusion is a
    -- DEFINITIVE proof that those bytes can never be included. EVM has no such
    -- field -- a signed EVM transaction is valid forever -- so an EVM leg must
    -- never reach here, and the nonce test below is what stops it. Removing
    -- that test would let an EVM leg release its fee hold and re-plan while the
    -- original signed transaction is still minable, which is a double spend.
    IF NEW.status = 'expired_unsent' AND OLD.status <> 'expired_unsent' THEN
        -- ORDER BY generation DESC LIMIT 1, not an unordered read.
        --
        -- uq_evm_sweep_nonce_allocations_execution_generation permits ONE
        -- allocation per generation, so a leg that was reclaimed carries more
        -- than one. Without an ordering this proof would test the nonce-is-NULL
        -- and intent-exists facts against whichever row the scan happened to
        -- return -- possibly a terminalised earlier allocation -- while the live
        -- one told a different story. assert_evm_sweep_broadcast_state_consistency
        -- already orders its equivalent lookup; this did not.
        SELECT allocation.nonce, intent.id, intent.tx_hash
          INTO allocated_nonce, expired_intent_id, expired_intent_hash
          FROM public.evm_sweep_nonce_allocations AS allocation
          LEFT JOIN public.evm_sweep_signed_transaction_intents AS intent
            ON intent.evm_sweep_nonce_allocation_id = allocation.id
         WHERE allocation.evm_sweep_leg_execution_id = OLD.id
         ORDER BY allocation.generation DESC
         LIMIT 1;
        IF NOT FOUND THEN
            RAISE EXCEPTION 'an EVM sweep execution with no allocation cannot expire unsent'
                USING ERRCODE = '23514';
        END IF;
        IF allocated_nonce IS NOT NULL THEN
            RAISE EXCEPTION 'a nonce-bearing sweep execution has no expiration and cannot expire unsent'
                USING ERRCODE = '55000';
        END IF;
        IF expired_intent_id IS NULL THEN
            RAISE EXCEPTION 'an unsigned sweep execution cannot expire unsent'
                USING ERRCODE = '23514';
        END IF;
        -- ── The second no-send proof: rejected before send (version 28) ──
        --
        -- A broadcast attempt durably rejected BEFORE its send is this
        -- system's own record that the bytes never left the process
        -- (`rejected`, network_send_attempted false). Every attempt of the
        -- intent must say so: one ambiguous or accepted attempt means the
        -- bytes may be on the wire, and only an expiration can answer that.
        -- This proof is family-neutral and available at once; the expiration
        -- proof below is only needed when the bytes may have been sent.
        SELECT EXISTS (
                   SELECT 1
                     FROM public.evm_sweep_broadcast_attempts AS attempt
                    WHERE attempt.signed_transaction_intent_id = expired_intent_id
               ) AND NOT EXISTS (
                   SELECT 1
                     FROM public.evm_sweep_broadcast_attempts AS attempt
                    WHERE attempt.signed_transaction_intent_id = expired_intent_id
                      AND NOT (
                          attempt.status = 'rejected' AND
                          (attempt.safe_context->>'network_send_attempted') = 'false'
                      )
               )
          INTO rejected_before_send;
        IF NOT rejected_before_send THEN
            -- ── The expiration proofs, one per family (version 30) ──────
            --
            -- Each family's signed bytes carry their own horizon, and each
            -- sidecar holds it. Tron: the expiration inside the bytes, against
            -- the chain's clock (version 43). XRPL: LastLedgerSequence, compared with the ledger the
            -- scanner has committed (next_position is the first ledger not
            -- yet scanned, so every ledger below it is in chain_transactions).
            -- Solana: lastValidBlockHeight, a BLOCK HEIGHT, compared with the
            -- height of the newest canonical block the scanner committed,
            -- which the Solana source records in the block's metadata; slots
            -- skip and heights do not, so a checkpoint position cannot stand
            -- in for it. An intent with no sidecar at all has no proof.
            SELECT sidecar.expiration
              INTO intent_expiration
              FROM public.tron_sweep_transaction_intents AS sidecar
             WHERE sidecar.signed_transaction_intent_id = expired_intent_id;
            IF FOUND THEN
                IF NOT public.tron_sweep_expiration_has_passed(expired_intent_id) THEN
                    RAISE EXCEPTION 'a sweep intent whose expiration the scanner has not passed cannot be terminalized unsent'
                        USING ERRCODE = '55000';
                END IF;
            ELSE
                SELECT sidecar.last_ledger_sequence
                  INTO xrpl_last_ledger
                  FROM public.xrpl_sweep_transaction_intents AS sidecar
                 WHERE sidecar.signed_transaction_intent_id = expired_intent_id;
                IF FOUND THEN
                    IF NOT EXISTS (
                        SELECT 1
                          FROM public.chain_sync_checkpoints AS checkpoint
                         WHERE checkpoint.blockchain_id = OLD.blockchain_id
                           AND checkpoint.stream = 'live:xrpl:canonical:v1'
                           AND checkpoint.halted_at IS NULL
                           AND checkpoint.scanner_stale IS FALSE
                           AND checkpoint.last_error IS NULL
                           -- One past the last ledger: the scanner may still rewind that one.
                           AND checkpoint.next_position > xrpl_last_ledger + 1
                    ) THEN
                        RAISE EXCEPTION 'a sweep intent whose last ledger the scanner has not passed cannot be terminalized unsent'
                            USING ERRCODE = '55000';
                    END IF;
                ELSE
                    SELECT sidecar.last_valid_block_height
                      INTO solana_horizon
                      FROM public.solana_sweep_transaction_intents AS sidecar
                     WHERE sidecar.signed_transaction_intent_id = expired_intent_id;
                    IF NOT FOUND THEN
                        RAISE EXCEPTION 'expiring a sweep intent unsent requires its protocol expiration record'
                            USING ERRCODE = '23503';
                    END IF;
                    SELECT (block.metadata->>'block_height')::bigint
                      INTO observed_height
                      FROM public.chain_blocks AS block
                     WHERE block.blockchain_id = OLD.blockchain_id
                       AND block.status = 'canonical'
                       AND (block.metadata->>'block_height') IS NOT NULL
                       AND EXISTS (
                           SELECT 1
                             FROM public.chain_sync_checkpoints AS checkpoint
                            WHERE checkpoint.blockchain_id = OLD.blockchain_id
                              AND checkpoint.stream = 'live:solana:canonical:v1'
                              AND checkpoint.halted_at IS NULL
                              AND checkpoint.scanner_stale IS FALSE
                              AND checkpoint.last_error IS NULL
                       )
                     ORDER BY block.position DESC
                     LIMIT 1;
                    IF observed_height IS NULL OR observed_height <= solana_horizon THEN
                        RAISE EXCEPTION 'a sweep intent whose blockhash horizon the scanner has not passed cannot be terminalized unsent'
                            USING ERRCODE = '55000';
                    END IF;
                END IF;
            END IF;
        END IF;
        -- A started attempt is a send this transaction does not own the
        -- outcome of. Terminalizing under it would race the worker that is
        -- still inside its RPC call.
        IF EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.signed_transaction_intent_id = expired_intent_id
               AND attempt.status = 'started'
        ) THEN
            RAISE EXCEPTION 'a sweep intent with a started broadcast attempt cannot expire unsent'
                USING ERRCODE = '40001';
        END IF;
        -- And the chain must not already hold it. Expiration proves it cannot
        -- be included FROM NOW ON; it says nothing about a block that already
        -- included it before the deadline.
        IF EXISTS (
            SELECT 1
              FROM public.chain_transactions AS chain_transaction
             WHERE chain_transaction.blockchain_id = OLD.blockchain_id
               AND chain_transaction.tx_hash = expired_intent_hash
               AND chain_transaction.state <> 'reverted'
        ) THEN
            RAISE EXCEPTION 'a sweep intent already on the chain cannot expire unsent'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND
         NEW.status IN ('signing','failed','cancelled')) OR
        (OLD.status = 'signing' AND
         NEW.status IN (
             'broadcast','reconciliation_required','failed',
             'operator_attention','cancelled','expired_unsent'
         )) OR
        (OLD.status = 'broadcast' AND
         NEW.status IN (
             'settled','reconciliation_required','operator_attention',
             'expired_unsent'
         )) OR
        (OLD.status = 'reconciliation_required' AND
         NEW.status IN ('broadcast','operator_attention','expired_unsent')) OR
        (OLD.status = 'operator_attention' AND NEW.status = 'expired_unsent') OR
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
            ELSIF NOT has_nonce_allocation AND NOT has_signed_intent AND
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
$function$;

-- The exit resolves the open case of the leg it ends, as expired_unsent.
ALTER TABLE public.evm_sweep_reconciliation_cases
    DROP CONSTRAINT ck_evm_sweep_reconciliation_resolution;
ALTER TABLE public.evm_sweep_reconciliation_cases
    ADD CONSTRAINT ck_evm_sweep_reconciliation_resolution CHECK (
        (status = 'resolved'
            AND resolution_code IS NOT NULL
            AND resolution_code IN ('observed_exact_transaction', 'rebroadcast_accepted', 'nonce_consumed_elsewhere',
                                    'expired_unsent')
            AND resolution_actor_id IS NOT NULL AND btrim(resolution_actor_id) <> ''
            AND resolved_at IS NOT NULL)
        OR (status <> 'resolved'
            AND resolution_code IS NULL AND resolution_actor_id IS NULL
            AND resolved_at IS NULL)
    );

CREATE OR REPLACE FUNCTION public.protect_evm_sweep_reconciliation_case() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    db_now TIMESTAMPTZ := clock_timestamp();
    has_started_fence_attempt BOOLEAN;
    no_send_refund BOOLEAN;
    consumed_exit BOOLEAN;
    expired_exit BOOLEAN;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'EVM sweep reconciliation cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.evm_sweep_leg_execution_id IS DISTINCT FROM OLD.evm_sweep_leg_execution_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.broadcast_attempt_id IS DISTINCT FROM OLD.broadcast_attempt_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.created_by IS DISTINCT FROM OLD.created_by OR
       NEW.max_attempts IS DISTINCT FROM OLD.max_attempts OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'EVM sweep reconciliation identity is immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'EVM sweep reconciliation updated_at cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'resolved' AND
       NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal EVM sweep reconciliation is immutable'
            USING ERRCODE = '55000';
    END IF;
    -- Version 53: a leg whose nonce another transaction took closes every open case beside it, evidence kept.
    consumed_exit := NEW.status = 'resolved' AND
        NEW.resolution_code IS NOT DISTINCT FROM 'nonce_consumed_elsewhere' AND
        OLD.status IN ('pending','retry','operator_attention') AND
        NEW.attention_reason_code IS NOT DISTINCT FROM OLD.attention_reason_code AND
        NEW.attention_requested_at IS NOT DISTINCT FROM OLD.attention_requested_at AND
        NEW.lease_fencing_token = OLD.lease_fencing_token AND
        NEW.attempt_count = OLD.attempt_count AND
        NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
        NEW.last_safe_error_code IS NOT DISTINCT FROM OLD.last_safe_error_code AND
        NEW.last_error_at IS NOT DISTINCT FROM OLD.last_error_at AND
        NEW.safe_context = OLD.safe_context AND
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
              JOIN public.evm_sweep_nonce_allocations AS allocation
                ON allocation.evm_sweep_leg_execution_id = execution.id
               AND allocation.blockchain_id = execution.blockchain_id
             WHERE execution.id = OLD.evm_sweep_leg_execution_id
               AND execution.status = 'operator_attention'
               AND execution.attention_reason_code = 'nonce_consumed_elsewhere'
               AND allocation.status = 'replaced'
        );
    -- Version 103: a leg that expired unsent closes its open cases the same way; its bytes can never land.
    expired_exit := NEW.status = 'resolved' AND
        NEW.resolution_code IS NOT DISTINCT FROM 'expired_unsent' AND
        OLD.status IN ('pending','retry','operator_attention') AND
        NEW.attention_reason_code IS NOT DISTINCT FROM OLD.attention_reason_code AND
        NEW.attention_requested_at IS NOT DISTINCT FROM OLD.attention_requested_at AND
        NEW.lease_fencing_token = OLD.lease_fencing_token AND
        NEW.attempt_count = OLD.attempt_count AND
        NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
        NEW.last_safe_error_code IS NOT DISTINCT FROM OLD.last_safe_error_code AND
        NEW.last_error_at IS NOT DISTINCT FROM OLD.last_error_at AND
        NEW.safe_context = OLD.safe_context AND
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_leg_executions AS execution
             WHERE execution.id = OLD.evm_sweep_leg_execution_id
               AND execution.status = 'expired_unsent'
        );
    -- The one way out of operator_attention: the chain holds the exact signed hash, not reverted.
    IF OLD.status = 'operator_attention' AND NEW IS DISTINCT FROM OLD AND NOT consumed_exit AND NOT expired_exit AND (
        NEW.status = 'resolved' AND
        NEW.resolution_code = 'observed_exact_transaction' AND
        NEW.attention_reason_code IS NOT DISTINCT FROM OLD.attention_reason_code AND
        NEW.attention_requested_at IS NOT DISTINCT FROM OLD.attention_requested_at AND
        NEW.lease_fencing_token = OLD.lease_fencing_token AND
        NEW.attempt_count = OLD.attempt_count AND
        NEW.last_attempt_at IS NOT DISTINCT FROM OLD.last_attempt_at AND
        NEW.last_safe_error_code IS NOT DISTINCT FROM OLD.last_safe_error_code AND
        NEW.last_error_at IS NOT DISTINCT FROM OLD.last_error_at AND
        NEW.safe_context = OLD.safe_context AND
        EXISTS (
            SELECT 1
              FROM public.evm_sweep_signed_transaction_intents AS intent
              JOIN public.chain_transactions AS landed
                ON landed.blockchain_id = intent.blockchain_id
               AND landed.tx_hash = intent.tx_hash
             WHERE intent.id = OLD.signed_transaction_intent_id
               AND intent.evm_sweep_leg_execution_id = OLD.evm_sweep_leg_execution_id
               AND intent.blockchain_id = OLD.blockchain_id
               AND landed.state <> 'reverted'
        )
    ) IS NOT TRUE THEN
        RAISE EXCEPTION 'an escalated EVM sweep reconciliation may only adopt its exact landed transaction'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status IN ('pending','retry') AND NEW.status = 'running') OR
        (OLD.status IN ('pending','retry') AND
         NEW.status = 'operator_attention') OR
        (OLD.status = 'running' AND
         NEW.status IN ('retry','operator_attention','resolved')) OR
        (OLD.status = 'operator_attention' AND NEW.status = 'resolved') OR
        (OLD.status IN ('pending','retry') AND NEW.status = 'resolved' AND (consumed_exit OR expired_exit))
    ) THEN
        RAISE EXCEPTION 'invalid EVM sweep reconciliation status transition % -> %',
            OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;

    IF OLD.status = 'running' THEN
        SELECT EXISTS (
            SELECT 1
              FROM public.evm_sweep_broadcast_attempts AS attempt
             WHERE attempt.reconciliation_case_id = OLD.id
               AND attempt.reconciliation_fencing_token =
                   OLD.lease_fencing_token
               AND attempt.status = 'started'
        ) INTO has_started_fence_attempt;
    END IF;

    -- Version 56: a fee cap below the head's base fee, or a node that could not answer, sent nothing, so no attempt
    -- carries the claim's fence; a pre-send nonce read that failed left its own attempt rejected unsent. Either way
    -- the claim is refunded.
    no_send_refund := OLD.status = 'running' AND NEW.status = 'retry' AND
        NEW.attempt_count = OLD.attempt_count - 1 AND (
            (COALESCE(NEW.last_safe_error_code, '') IN (
                 'reconciliation_max_fee_below_base_fee', 'reconciliation_lookup_failed') AND NOT EXISTS (
                SELECT 1
                  FROM public.evm_sweep_broadcast_attempts AS attempt
                 WHERE attempt.reconciliation_case_id = OLD.id
                   AND attempt.reconciliation_fencing_token = OLD.lease_fencing_token
            )) OR
            (NEW.last_safe_error_code IS NOT DISTINCT FROM 'reconciliation_pre_send_failed' AND NOT EXISTS (
                SELECT 1
                  FROM public.evm_sweep_broadcast_attempts AS attempt
                 WHERE attempt.reconciliation_case_id = OLD.id
                   AND attempt.reconciliation_fencing_token = OLD.lease_fencing_token
                   AND (attempt.status <> 'rejected' OR
                        attempt.safe_error_code IS DISTINCT FROM 'reconciliation_pre_send_failed')
            ) AND EXISTS (
                SELECT 1
                  FROM public.evm_sweep_broadcast_attempts AS attempt
                 WHERE attempt.reconciliation_case_id = OLD.id
                   AND attempt.reconciliation_fencing_token = OLD.lease_fencing_token
            ))
        );

    IF NEW.status IS NOT DISTINCT FROM OLD.status THEN
        IF OLD.status = 'running' THEN
            IF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
               NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
               NEW.lease_fencing_token <> OLD.lease_fencing_token OR
               NEW.attempt_count <> OLD.attempt_count OR
               NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
               OLD.lease_expires_at <= db_now OR
               NEW.lease_expires_at < OLD.lease_expires_at OR
               NEW.lease_expires_at <= db_now THEN
                RAISE EXCEPTION 'invalid EVM sweep reconciliation heartbeat'
                    USING ERRCODE = '40001';
            END IF;
        ELSIF NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
              NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
              NEW.lease_expires_at IS DISTINCT FROM OLD.lease_expires_at OR
              NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token OR
              NEW.attempt_count IS DISTINCT FROM OLD.attempt_count OR
              NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
              NEW.resolution_code IS DISTINCT FROM OLD.resolution_code OR
              NEW.resolution_actor_id IS DISTINCT FROM OLD.resolution_actor_id OR
              NEW.resolved_at IS DISTINCT FROM OLD.resolved_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation ownership and result can change only through a fenced transition'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status IN ('pending','retry') AND NEW.status = 'running' THEN
        IF OLD.next_attempt_at IS NULL OR OLD.next_attempt_at > db_now OR
           OLD.attempt_count >= OLD.max_attempts OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.lease_acquired_at IS NULL OR
           NEW.lease_expires_at <= NEW.lease_acquired_at OR
           NEW.last_attempt_at IS DISTINCT FROM NEW.lease_acquired_at OR
           NEW.next_attempt_at IS NOT NULL OR
           NEW.updated_at < NEW.lease_acquired_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation claim requires due work and exact next fence'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'running' AND NEW.status = 'retry' THEN
        IF has_started_fence_attempt OR
           (OLD.attempt_count >= OLD.max_attempts AND NOT no_send_refund) OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           (NEW.attempt_count <> OLD.attempt_count AND NOT no_send_refund) OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at OR
           NEW.next_attempt_at IS NULL OR NEW.next_attempt_at < db_now OR
           NEW.last_safe_error_code IS NULL OR
           NEW.last_error_at IS NULL THEN
            RAISE EXCEPTION 'EVM sweep reconciliation retry requires terminalized send evidence and a classified schedule'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status IN ('pending','retry') AND
          NEW.status = 'operator_attention' THEN
        IF OLD.attempt_count < OLD.max_attempts OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'only exhausted EVM sweep reconciliation may escalate without a new claim'
                USING ERRCODE = '40001';
        END IF;
    ELSIF OLD.status = 'running' AND
          NEW.status IN ('operator_attention','resolved') THEN
        IF has_started_fence_attempt OR
           NEW.lease_fencing_token <> OLD.lease_fencing_token OR
           NEW.attempt_count <> OLD.attempt_count OR
           NEW.last_attempt_at IS DISTINCT FROM OLD.last_attempt_at THEN
            RAISE EXCEPTION 'EVM sweep reconciliation completion requires its exact fenced attempt to be terminal'
                USING ERRCODE = '40001';
        END IF;
        IF NEW.status = 'resolved' AND
           NEW.resolution_actor_id IS DISTINCT FROM OLD.lease_owner THEN
            RAISE EXCEPTION 'resolved EVM sweep reconciliation must record its fenced worker'
                USING ERRCODE = '40001';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

-- Cases of legs that expired before this release resolve once, under the same code.
UPDATE public.evm_sweep_reconciliation_cases AS reconciliation
   SET status = 'resolved', resolution_code = 'expired_unsent', resolution_actor_id = 'migration-103',
       resolved_at = clock_timestamp(), next_attempt_at = NULL, updated_at = clock_timestamp()
 WHERE reconciliation.status IN ('pending','retry','operator_attention')
   AND EXISTS (
       SELECT 1
         FROM public.evm_sweep_leg_executions AS execution
        WHERE execution.id = reconciliation.evm_sweep_leg_execution_id
          AND execution.status = 'expired_unsent'
   );

COMMIT;
