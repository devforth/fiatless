BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 244 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- A transaction the scanner could not read, by its id in one block, and the person's decision to leave it out. The
-- scanner names it and asks for the decision; the Skip door writes it. signers are proven, by a signature or a mark of
-- the node's; sender is only what the last answer claims, NULL when it does not show that and every signer.
CREATE TABLE public.unreadable_transactions (
    blockchain_id uuid NOT NULL,
    block_hash text NOT NULL,
    tx_hash text NOT NULL,
    block_position bigint NOT NULL,
    signers text[] NOT NULL,
    sender text,
    asked_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    skip_audit_event_id uuid,
    CONSTRAINT unreadable_transactions_pkey PRIMARY KEY (blockchain_id, block_hash, tx_hash),
    CONSTRAINT fk_unreadable_transactions_blockchain FOREIGN KEY (blockchain_id) REFERENCES public.blockchains (id),
    CONSTRAINT fk_unreadable_transactions_skip_audit_event FOREIGN KEY (skip_audit_event_id)
        REFERENCES public.audit_events (id)
);
COMMENT ON TABLE public.unreadable_transactions IS
    'A transaction the scanner could not read, by its id in one block, with the addresses proven to have signed it, '
    'the one the node says sent it (NULL when its answer does not show that for sure) and when it was last asked for. '
    'The scanner leaves it out only while it still cannot read it, skip_audit_event_id names a person''s decision and '
    'nothing proves it one of ours.';

GRANT SELECT, INSERT, UPDATE (signers, sender, asked_at, skip_audit_event_id) ON public.unreadable_transactions
   TO fiatless_runtime;

COMMIT;
