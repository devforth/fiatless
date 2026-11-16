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

-- A payout claim that signed nothing goes back refunded on one more no-send code: a Tron token payout whose energy at
-- today's price needs a fee limit above what the lane may sign waits until the price falls or the limit is raised.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_lease_fence() RETURNS trigger
    LANGUAGE plpgsql
    AS $$
BEGIN
    IF NEW.lease_fencing_token < OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'withdrawal lease fencing token cannot decrease'
            USING ERRCODE = '55000';
    END IF;

    IF OLD.status = 'queued' AND NEW.status = 'signing' THEN
        IF NEW.lease_fencing_token <> OLD.lease_fencing_token + 1 OR
           NEW.attempt_count <> OLD.attempt_count + 1 OR
           NEW.last_attempt_at IS NULL THEN
            RAISE EXCEPTION 'a withdrawal signing claim must increment its fence/attempt and record attempt time exactly once'
                USING ERRCODE = '23514';
        END IF;
    ELSIF NEW.lease_fencing_token IS DISTINCT FROM OLD.lease_fencing_token THEN
        RAISE EXCEPTION 'withdrawal lease fencing token may change only when queued work is claimed for signing'
            USING ERRCODE = '23514';
    END IF;
    -- NULL, as a missing last_error makes it, is no proof of a refund.
    IF NOT (OLD.status = 'queued' AND NEW.status = 'signing') AND
       NEW.attempt_count IS DISTINCT FROM OLD.attempt_count AND NOT COALESCE((
           OLD.status = 'signing' AND NEW.status = 'queued' AND
           NEW.attempt_count = OLD.attempt_count - 1 AND ((
               (NEW.last_error IN ('rpc_estimate_failed', 'reference_block_unavailable', 'blockhash_unavailable',
                                   'destination_token_account_unknown', 'trust_line_unavailable',
                                   'canonical_checkpoint_unavailable', 'project_account_frozen',
                                   'treasury_funds_insufficient', 'signing_interrupted',
                                   'validated_ledger_unchanged', 'network_fee_above_limit') OR
                -- This claim's own attempt re-sent an earlier claim's bytes and the node did not answer.
                (NEW.last_error = 'send_outcome_unknown' AND EXISTS (
                     SELECT 1
                       FROM public.outbound_broadcast_attempts AS resent
                      WHERE resent.withdrawal_id = OLD.id
                        AND resent.withdrawal_fencing_token = OLD.lease_fencing_token
                        AND resent.safe_error_code = NEW.last_error))) AND
               NOT EXISTS (
                   SELECT 1
                     FROM public.signed_transaction_intents AS intent
                    WHERE intent.withdrawal_id = OLD.id
                      AND intent.withdrawal_fencing_token = OLD.lease_fencing_token)) OR
               -- This claim's own send of a Bitcoin version, whichever claim signed it, recorded this refusal.
               (NEW.last_error IN ('node_not_ready', 'fee_below_node_floor') AND EXISTS (
                    SELECT 1
                      FROM public.outbound_broadcast_attempts AS sent
                      JOIN public.signed_transaction_intents AS intent
                        ON intent.id = sent.signed_transaction_intent_id
                     WHERE sent.withdrawal_id = OLD.id
                       AND sent.withdrawal_fencing_token = OLD.lease_fencing_token
                       AND sent.safe_error_code = NEW.last_error
                       AND intent.protocol = 'bitcoin')))), FALSE) THEN
        RAISE EXCEPTION 'withdrawal attempt count may change only on a fenced signing claim or a no-send refund'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'signing' AND NEW.status = 'signing' AND (
       NEW.lease_owner IS DISTINCT FROM OLD.lease_owner OR
       NEW.lease_acquired_at IS DISTINCT FROM OLD.lease_acquired_at OR
       NEW.lease_expires_at < OLD.lease_expires_at) THEN
        RAISE EXCEPTION 'running withdrawal lease ownership is fenced and expiry cannot decrease'
            USING ERRCODE = '40001';
    END IF;
    RETURN NEW;
END;
$$;

COMMIT;
