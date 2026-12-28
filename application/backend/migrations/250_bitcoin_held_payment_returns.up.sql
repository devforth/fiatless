-- A held Bitcoin payment sent to the address the shop named: a sweep run that names its hold, at most one live or paid
-- a hold. It runs beside the network's one consolidation in flight.
ALTER TABLE public.bitcoin_sweep_runs
    ADD COLUMN payment_hold_id uuid,
    ADD CONSTRAINT fk_bitcoin_sweep_runs_payment_hold FOREIGN KEY (payment_hold_id)
        REFERENCES public.payment_holds (id) ON DELETE RESTRICT;
COMMENT ON COLUMN public.bitcoin_sweep_runs.treasury_address IS
    'Where the run pays: the treasury, or for a held payment (payment_hold_id) the address its shop named.';

CREATE UNIQUE INDEX uq_bitcoin_sweep_runs_live_return ON public.bitcoin_sweep_runs (payment_hold_id)
    WHERE payment_hold_id IS NOT NULL AND status <> 'failed';

-- The hold's newest run, a failed one too; the foreign key asks it for each hold a start-over deletes.
CREATE INDEX idx_bitcoin_sweep_runs_payment_hold ON public.bitcoin_sweep_runs (payment_hold_id, created_at)
    WHERE payment_hold_id IS NOT NULL;

DROP INDEX public.uq_bitcoin_sweep_runs_in_flight;
CREATE UNIQUE INDEX uq_bitcoin_sweep_runs_in_flight ON public.bitcoin_sweep_runs (blockchain_id)
    WHERE status IN ('queued', 'signing', 'broadcast') AND payment_hold_id IS NULL;

-- The console names the transaction a held payment left by.
GRANT SELECT (id, payment_hold_id) ON public.bitcoin_sweep_runs TO fiatless_admin;
GRANT SELECT (run_id, blockchain_id, txid) ON public.bitcoin_sweep_intents TO fiatless_admin;
