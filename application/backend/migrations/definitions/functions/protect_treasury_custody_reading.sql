-- Rule: a treasury custody reading keeps its network and asset and moves forward only, but for one further past the
--   scanner than any reader may place it, which gives way.
-- Mechanism: re-check only, before the update.
-- Without it: an older chain reading could overwrite a newer one in the custody check.
CREATE OR REPLACE FUNCTION public.protect_treasury_custody_reading() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id
       OR NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id THEN
        RAISE EXCEPTION 'a treasury custody reading keeps its network and asset'
            USING ERRCODE = '55000';
    END IF;
    -- 216000 is treasurycustody.MaxLead. With no live scanner there is no bound, so nothing goes back.
    IF NEW.position < OLD.position AND (OLD.position - 216000 >= (
           SELECT max(checkpoint.next_position) FROM public.chain_sync_checkpoints AS checkpoint
            WHERE checkpoint.blockchain_id = OLD.blockchain_id
              AND checkpoint.stream ~ '^live:[a-z0-9-]+:canonical:v1$')) IS NOT TRUE THEN
        RAISE EXCEPTION 'treasury custody moves forward only: position % is behind %', NEW.position, OLD.position
            USING ERRCODE = '55000';
    END IF;
    IF (NEW.position, NEW.block_hash, NEW.source, NEW.treasury_balance)
       IS DISTINCT FROM (OLD.position, OLD.block_hash, OLD.source, OLD.treasury_balance) THEN
        NEW.evaluated_at := NULL;
        NEW.unsettled_reason := NULL;
        NEW.treasury_counted := NULL;
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_treasury_custody_reading() IS
    'Rule: a treasury custody reading keeps its network and asset and moves forward only, but for one further past '
    'the scanner than any reader may place it, which gives way. Mechanism: re-check only, before the update. Without '
    'it: an older chain reading could overwrite a newer one in the custody check.';

REVOKE ALL ON FUNCTION public.protect_treasury_custody_reading() FROM PUBLIC;

-- Rule: a treasury custody reading keeps its network and asset and moves forward only, but for one further past the
--   scanner than any reader may place it, which gives way.
-- Mechanism: re-check only: BEFORE UPDATE row trigger running protect_treasury_custody_reading.
-- Without it: an older chain reading could overwrite a newer one in the custody check.
CREATE OR REPLACE TRIGGER treasury_custody_reading_guard BEFORE UPDATE ON public.treasury_custody FOR EACH ROW EXECUTE FUNCTION public.protect_treasury_custody_reading();
COMMENT ON TRIGGER treasury_custody_reading_guard ON public.treasury_custody IS
    'Rule: a treasury custody reading keeps its network and asset and moves forward only, but for one further past '
    'the scanner than any reader may place it, which gives way. Mechanism: re-check only: BEFORE UPDATE row trigger '
    'running protect_treasury_custody_reading. Without it: an older chain reading could overwrite a newer one in the '
    'custody check.';
