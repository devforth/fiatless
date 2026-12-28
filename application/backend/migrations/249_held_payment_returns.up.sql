-- A held payment sent to the address the shop named: a sweep that names its hold, at most one live or paid a hold.
ALTER TABLE public.withdrawals
    ADD COLUMN payment_hold_id uuid,
    ADD CONSTRAINT ck_withdrawals_payment_hold CHECK (payment_hold_id IS NULL OR kind = 'sweep'),
    ADD CONSTRAINT fk_withdrawals_payment_hold FOREIGN KEY (payment_hold_id)
        REFERENCES public.payment_holds (id) ON DELETE RESTRICT;

CREATE UNIQUE INDEX uq_withdrawals_live_return ON public.withdrawals (payment_hold_id)
    WHERE payment_hold_id IS NOT NULL AND status <> 'failed';

-- The hold's newest send, a failed one too; the foreign key asks it for each hold a start-over deletes.
CREATE INDEX idx_withdrawals_payment_hold ON public.withdrawals (payment_hold_id, created_at)
    WHERE payment_hold_id IS NOT NULL;

-- What the payout limits count of the last 24 hours.
CREATE INDEX idx_payment_holds_sent ON public.payment_holds (answered_at) WHERE destination_address IS NOT NULL;

-- What each planner pass sends.
CREATE INDEX idx_payment_holds_sending ON public.payment_holds (blockchain_id) WHERE status = 'sending';
