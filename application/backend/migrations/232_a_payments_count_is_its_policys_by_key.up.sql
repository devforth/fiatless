BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 232 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Locked first, in the order a running api's block write takes them. Its confirmation worker takes the last two the
-- other way round, but the checkpoint before both, so it cannot deadlock with the change either.
LOCK TABLE public.chain_sync_checkpoints, public.confirmation_policies, public.chain_transactions
    IN ACCESS EXCLUSIVE MODE;

-- A payment's required count is its policy's by key too, so no trigger reads the policy on every write of a payment.
ALTER TABLE public.confirmation_policies
    ADD CONSTRAINT uq_confirmation_policies_required_count UNIQUE (id, version, blockchain_id, required_confirmation_count);
ALTER TABLE public.chain_transactions
    DROP CONSTRAINT fk_chain_transactions_policy,
    ADD CONSTRAINT fk_chain_transactions_policy
        FOREIGN KEY (effective_policy_id, effective_policy_version, blockchain_id, required_confirmation_count)
        REFERENCES public.confirmation_policies (id, version, blockchain_id, required_confirmation_count) ON DELETE RESTRICT;

COMMIT;
