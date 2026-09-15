BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 26 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Version 26 — a confirmed Tron transaction that cost nothing carries a fee
-- of zero, not an unknown one.
--
-- The Tron decoder (internal/chainsync/tron/decoder.go) recorded a
-- transaction's fee only inside the branch that emits the fee EFFECT, so a
-- free transaction -- an account paying with free or staked bandwidth, which
-- on Tron is ordinary -- reached chain_transactions with fee NULL and
-- raw_fee NULL. To the ledger NULL means "not known yet", never zero, and
-- both settlements key on it: outbound withdrawal settlement selects only
-- `transaction.fee IS NOT NULL`, so a free payout that reached the chain sat
-- in `broadcast` with its holds forever and the task reported success every
-- cycle; sweep settlement refuses an empty fee as
-- "EVM sweep settlement conflicts with persisted evidence", ten times a
-- minute. On Nile, 2026-09-14, the first sweep and the first withdrawal that
-- ever reached the chain were both free and both stuck, with 76 of 518
-- confirmed rows on that install carrying fee NULL.
--
-- The decoder now records the fee unconditionally. This version repairs what
-- it already wrote: for a CONFIRMED Tron transaction with no fee effect, the
-- fee was zero by construction -- that decoder emitted a fee effect for every
-- positive fee -- so setting it to zero states what the chain already said.
-- Scoped three ways so it can state nothing else: the Tron family only (the
-- one whose decoder had the gap), confirmed rows only (a pending row's fee is
-- genuinely unknown), and rows with no fee effect (a positive fee always has
-- one). ck_chain_transactions_fee requires fee and raw_fee to be set together.
UPDATE chain_transactions AS transaction
   SET fee = 0, raw_fee = '0', updated_at = clock_timestamp()
 WHERE transaction.fee IS NULL
   AND transaction.state = 'confirmed'
   AND EXISTS (
       SELECT 1 FROM chain_runtime_identities AS runtime
        WHERE runtime.blockchain_id = transaction.blockchain_id
          AND runtime.namespace = 'tron'
   )
   AND NOT EXISTS (
       SELECT 1
         FROM chain_events AS event
         JOIN chain_effects AS effect ON effect.event_id = event.id
        WHERE event.chain_transaction_id = transaction.id
          AND effect.kind = 'fee'
   );

DO $proof$
DECLARE
    remaining BIGINT;
BEGIN
    SELECT count(*) INTO remaining
      FROM chain_transactions AS transaction
     WHERE transaction.fee IS NULL
       AND transaction.state = 'confirmed'
       AND EXISTS (
           SELECT 1 FROM chain_runtime_identities AS runtime
            WHERE runtime.blockchain_id = transaction.blockchain_id
              AND runtime.namespace = 'tron')
       AND NOT EXISTS (
           SELECT 1 FROM chain_events AS event
             JOIN chain_effects AS effect ON effect.event_id = event.id
            WHERE event.chain_transaction_id = transaction.id
              AND effect.kind = 'fee');
    IF remaining <> 0 THEN
        RAISE EXCEPTION 'migration 26 left % confirmed free Tron transactions with an unknown fee', remaining
            USING ERRCODE = '23514';
    END IF;
END;
$proof$;

COMMIT;
