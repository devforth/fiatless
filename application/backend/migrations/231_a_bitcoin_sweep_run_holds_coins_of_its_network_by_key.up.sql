BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 231 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Locked first, in the order a running api's block write takes them, which would otherwise deadlock with the changes.
LOCK TABLE public.bitcoin_sweep_intents, public.bitcoin_sweep_runs, public.bitcoin_utxo_reservations,
           public.bitcoin_transaction_intents IN ACCESS EXCLUSIVE MODE;

-- The key says what a trigger read: a sweep run's reservation exists, is of the run's network and is a consolidation's,
-- so no run names the coins a payout holds, not even one that signed.
ALTER TABLE public.bitcoin_utxo_reservations
    ADD CONSTRAINT uq_bitcoin_utxo_reservations_purpose UNIQUE (id, blockchain_id, purpose);
ALTER TABLE public.bitcoin_sweep_runs
    ADD COLUMN reservation_purpose text NOT NULL GENERATED ALWAYS AS ('consolidation') STORED,
    DROP CONSTRAINT fk_bitcoin_sweep_runs_reservation,
    ADD CONSTRAINT fk_bitcoin_sweep_runs_reservation FOREIGN KEY (reservation_id, blockchain_id, reservation_purpose)
        REFERENCES public.bitcoin_utxo_reservations (id, blockchain_id, purpose) ON DELETE RESTRICT;

-- Always its default 0: nothing writes or reads it. Its range check goes with it.
ALTER TABLE public.bitcoin_sweep_intents DROP COLUMN lock_time;
ALTER TABLE public.bitcoin_transaction_intents DROP COLUMN lock_time;

COMMIT;
