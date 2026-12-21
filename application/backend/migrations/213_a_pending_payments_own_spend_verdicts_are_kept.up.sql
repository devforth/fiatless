BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 213 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Each pending transaction's own-spend verdicts, kept by the batch that writes it, so customer_payments reads a pending
-- payment by key. A change to what a verdict was judged from drops the row; a missing row costs only time.
CREATE TABLE public.pending_own_spend_verdicts (
    chain_transaction_id uuid NOT NULL,
    verdicts jsonb NOT NULL,
    CONSTRAINT pending_own_spend_verdicts_pkey PRIMARY KEY (chain_transaction_id),
    CONSTRAINT ck_pending_own_spend_verdicts_verdicts_object CHECK (jsonb_typeof(verdicts) = 'object'),
    CONSTRAINT fk_pending_own_spend_verdicts_transaction FOREIGN KEY (chain_transaction_id)
        REFERENCES public.chain_transactions (id) ON DELETE CASCADE
);
COMMENT ON TABLE public.pending_own_spend_verdicts IS
    'Per pending transaction, whether one of our wallets sent each asset it moves (asset id: true or false), as the '
    'batch that wrote it judged. Dropped when its inputs change; a missing row is read the slow way.';

-- Kept once and forgotten whole: never updated.
GRANT SELECT, INSERT, DELETE ON public.pending_own_spend_verdicts TO fiatless_runtime;

-- A wallet's insert asks whether a pending transaction names its address as the sender.
CREATE INDEX idx_chain_transactions_pending_sender
    ON public.chain_transactions (blockchain_id, lower(sender_address))
    WHERE state IN ('detected', 'confirming') AND sender_address IS NOT NULL;

COMMIT;
