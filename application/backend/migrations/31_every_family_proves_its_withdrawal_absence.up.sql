BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 31 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 31 — every account-model family proves its withdrawal's absence.
--
-- Since version 8 protect_withdrawal_identity_and_lifecycle admitted
-- broadcast -> queued through ONE proof, xrpl_signed_send_is_provably_absent.
-- A Solana or Tron withdrawal whose accepted send the network then dropped
-- (a blockhash that aged out, a ref-block window that closed) therefore had no
-- ending the schema would take: settlement needs a confirmed chain
-- transaction, adoption reads `signing`, and the requeue was refused. Both
-- lanes knew this and parked the row in `broadcast` with its holds active,
-- which is an operator's problem and a customer's wait.
--
-- What changes: two functions of the XRPL proof's exact shape, one per family,
-- and the arm takes any of the three. Each proof is three facts: this family
-- signed something for the withdrawal; ingestion has READ every block those
-- bytes could have been included in; and no chain transaction carries any hash
-- the withdrawal signed. The second is what makes the third mean anything: a
-- scanner that is merely behind is silent for the same reason an unincluded
-- transaction is. The horizon is the newest canonical block the checkpoint
-- points at, read for what each family's window is denominated in:
--   * Solana: last_valid_block_height, a block HEIGHT, against the height the
--     Solana source records on the block (chain_blocks.metadata->>'block_height',
--     since version 30). Slots skip, heights do not, so a checkpoint position
--     cannot stand in for it; a block without a height proves nothing.
--   * Tron: expiration, a chain TIMESTAMP inside the signed bytes, against the
--     block's block_time. A Tron block admits a transaction only while its
--     expiration is ahead of the chain clock, so a canonical block stamped past
--     it closes the window for every block after it, and the block itself was
--     read.
-- A reverted chain transaction is one a reorg dropped; with the window closed
-- it can never be included again, so it is not "on the chain" for either
-- proof, exactly as both lanes' adoption paths and this trigger's own
-- queued -> broadcast arms have always held. No table, column or CHECK
-- changes.
CREATE FUNCTION public.solana_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.solana_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.solana_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND NOT EXISTS (
                          SELECT 1
                            FROM public.chain_sync_checkpoints AS checkpoint
                            JOIN public.chain_blocks AS block
                              ON block.id = checkpoint.last_block_id
                             AND block.blockchain_id = checkpoint.blockchain_id
                             AND block.status = 'canonical'
                           WHERE checkpoint.blockchain_id = intent.blockchain_id
                             AND checkpoint.stream = 'live:solana:canonical:v1'
                             AND (block.metadata->>'block_height')::bigint >= intent.last_valid_block_height
                      )
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                 JOIN public.chain_transactions AS landed
                   ON landed.blockchain_id = signed.blockchain_id
                  AND landed.tx_hash = signed.tx_hash
                  AND landed.state <> 'reverted'
                WHERE signed.withdrawal_id = checked_withdrawal_id
                  AND signed.blockchain_id = checked_blockchain_id
                  AND signed.protocol = 'solana'
           );
$$;

ALTER FUNCTION public.solana_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.solana_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.solana_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) TO fiatless_runtime;

CREATE FUNCTION public.tron_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.tron_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.tron_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND NOT EXISTS (
                          SELECT 1
                            FROM public.chain_sync_checkpoints AS checkpoint
                            JOIN public.chain_blocks AS block
                              ON block.id = checkpoint.last_block_id
                             AND block.blockchain_id = checkpoint.blockchain_id
                             AND block.status = 'canonical'
                           WHERE checkpoint.blockchain_id = intent.blockchain_id
                             AND checkpoint.stream = 'live:tron:canonical:v1'
                             AND block.block_time > intent.expiration
                      )
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.signed_transaction_intents AS signed
                 JOIN public.chain_transactions AS landed
                   ON landed.blockchain_id = signed.blockchain_id
                  AND landed.tx_hash = signed.tx_hash
                  AND landed.state <> 'reverted'
                WHERE signed.withdrawal_id = checked_withdrawal_id
                  AND signed.blockchain_id = checked_blockchain_id
                  AND signed.protocol = 'tron'
           );
$$;

ALTER FUNCTION public.tron_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) OWNER TO fiatless_schema_owner;
REVOKE ALL ON FUNCTION public.tron_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) FROM PUBLIC;
GRANT ALL ON FUNCTION public.tron_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) TO fiatless_runtime;

-- The version 8 body with the one arm widened; everything else verbatim.
CREATE OR REPLACE FUNCTION public.protect_withdrawal_identity_and_lifecycle()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.allowlist_revision IS DISTINCT FROM OLD.allowlist_revision OR
       NEW.source IS DISTINCT FROM OLD.source OR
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

    IF OLD.status IN ('confirmed', 'failed', 'cancelled') AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'terminal withdrawal is immutable'
            USING ERRCODE = '55000';
    END IF;

    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'queued' AND NEW.status IN ('signing', 'failed', 'cancelled')) OR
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
                AND landed.state <> 'reverted'))
    ) THEN
        RAISE EXCEPTION 'invalid withdrawal status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$function$;

COMMIT;
