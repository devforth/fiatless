-- Rule: a chain transaction keeps its identity and confirmation policy snapshot, which is a version of its network's
--   policy and moves only to a higher count; a confirming or confirmed one points at a canonical inclusion block of
--   its network.
-- Mechanism: re-check only, before the insert or update.
-- Without it: a transaction could confirm under another network's policy or a lowered count, or by a block that is not
--   canonical.
CREATE OR REPLACE FUNCTION public.validate_chain_transaction_snapshot() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    policy_required BIGINT;
    block_position BIGINT;
    block_status text;
    canonical_block_hash TEXT;
BEGIN
    IF TG_OP = 'UPDATE' AND (
        NEW.id IS DISTINCT FROM OLD.id OR
        NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
        NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
        NEW.created_at IS DISTINCT FROM OLD.created_at OR
        (NEW.effective_policy_id, NEW.effective_policy_version, NEW.required_confirmation_count) IS DISTINCT FROM
            (OLD.effective_policy_id, OLD.effective_policy_version, OLD.required_confirmation_count)
        AND NEW.required_confirmation_count <= OLD.required_confirmation_count
    ) THEN
        RAISE EXCEPTION 'chain transaction identity and confirmation policy snapshot are immutable'
            USING ERRCODE = '55000';
    END IF;

    SELECT required_confirmation_count
      INTO policy_required
      FROM public.confirmation_policies
     WHERE id = NEW.effective_policy_id
       AND version = NEW.effective_policy_version
       AND blockchain_id = NEW.blockchain_id;

    IF NOT FOUND THEN
        RAISE EXCEPTION 'confirmation policy version does not belong to transaction blockchain'
            USING ERRCODE = '23503';
    END IF;

    IF NEW.required_confirmation_count IS DISTINCT FROM policy_required THEN
        RAISE EXCEPTION 'chain transaction confirmation snapshot differs from effective policy version'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.inclusion_block_id IS NOT NULL THEN
        SELECT position, status, block_hash
          INTO block_position, block_status, canonical_block_hash
          FROM public.chain_blocks
         WHERE id = NEW.inclusion_block_id
           AND blockchain_id = NEW.blockchain_id;

        IF NOT FOUND THEN
            RAISE EXCEPTION 'inclusion block does not belong to transaction blockchain'
                USING ERRCODE = '23503';
        END IF;
        IF block_position IS DISTINCT FROM NEW.inclusion_position OR
           canonical_block_hash IS DISTINCT FROM NEW.inclusion_block_hash THEN
            RAISE EXCEPTION 'inclusion block position/hash differs from transaction inclusion'
                USING ERRCODE = '23514';
        END IF;
        IF NEW.state IN ('confirming', 'confirmed') AND block_status <> 'canonical' THEN
            RAISE EXCEPTION 'confirming or confirmed transaction must reference a canonical inclusion block'
                USING ERRCODE = '23514';
        END IF;
    END IF;

    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_chain_transaction_snapshot() IS
    'Rule: a chain transaction keeps its identity and confirmation policy snapshot, which is a version of its '
    'network''s policy and moves only to a higher count; a confirming or confirmed one points at a canonical '
    'inclusion block of its network. Mechanism: re-check only, before the insert or update. Without it: a transaction '
    'could confirm under another network''s policy or a lowered count, or by a block that is not canonical.';

REVOKE ALL ON FUNCTION public.validate_chain_transaction_snapshot() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_chain_transaction_snapshot() TO fiatless_runtime;

-- Rule: a chain transaction keeps its identity and confirmation policy snapshot, which is a version of its network's
--   policy and moves only to a higher count; a confirming or confirmed one points at a canonical inclusion block of
--   its network.
-- Mechanism: re-check only: BEFORE INSERT or UPDATE row trigger running validate_chain_transaction_snapshot.
-- Without it: a transaction could confirm under another network's policy or a lowered count, or by a block that is not
--   canonical.
CREATE OR REPLACE TRIGGER chain_transactions_snapshot_guard BEFORE INSERT OR UPDATE ON public.chain_transactions FOR EACH ROW EXECUTE FUNCTION public.validate_chain_transaction_snapshot();
COMMENT ON TRIGGER chain_transactions_snapshot_guard ON public.chain_transactions IS
    'Rule: a chain transaction keeps its identity and confirmation policy snapshot, which is a version of its '
    'network''s policy and moves only to a higher count; a confirming or confirmed one points at a canonical '
    'inclusion block of its network. Mechanism: re-check only: BEFORE INSERT or UPDATE row trigger running '
    'validate_chain_transaction_snapshot. Without it: a transaction could confirm under another network''s policy or '
    'a lowered count, or by a block that is not canonical.';
