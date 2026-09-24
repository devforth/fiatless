BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 44 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 44 — a reverted XRPL send is not a landing.
--
-- Since version 8 xrpl_signed_send_is_provably_absent counted ANY chain
-- transaction carrying a signed hash as landed, a reverted one included, while
-- the lane's adoption reads only non-reverted rows. A payout whose ledger a
-- reorg took back was therefore neither adoptable nor provably absent: it kept
-- its holds in `broadcast` or `signing` forever. Version 31's Solana and Tron
-- proofs already read a reverted row as not landed.
--
-- The states are now exhaustive. No row, or only a reverted one: absent once
-- the canonical lane has read past every LastLedgerSequence the withdrawal
-- signed, since a reverted transaction reappears only inside its window. A
-- non-reverted row: landed. Every generation's hash counts. No table, column
-- or CHECK changes.
CREATE OR REPLACE FUNCTION public.xrpl_signed_send_is_provably_absent(checked_withdrawal_id uuid, checked_blockchain_id uuid) RETURNS boolean
    LANGUAGE sql STABLE
    SET search_path TO 'pg_catalog', 'public'
    AS $$
    SELECT EXISTS (
               SELECT 1
                 FROM public.xrpl_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
           )
       AND NOT EXISTS (
               SELECT 1
                 FROM public.xrpl_transaction_intents AS intent
                WHERE intent.withdrawal_id = checked_withdrawal_id
                  AND intent.blockchain_id = checked_blockchain_id
                  AND NOT EXISTS (
                          SELECT 1
                            FROM public.chain_sync_checkpoints AS checkpoint
                           WHERE checkpoint.blockchain_id = intent.blockchain_id
                             AND checkpoint.stream = 'live:xrpl:canonical:v1'
                             AND checkpoint.next_position > intent.last_ledger_sequence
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
                  AND signed.protocol = 'xrpl'
           );
$$;

COMMIT;
