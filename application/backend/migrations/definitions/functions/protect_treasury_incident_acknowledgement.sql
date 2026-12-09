-- Rule: a treasury incident is never deleted and changes only by being acknowledged, once.
-- Mechanism: re-check only, before the update or delete.
-- Without it: evidence of money that moved outside the gateway could be erased.
CREATE OR REPLACE FUNCTION public.protect_treasury_incident_acknowledgement() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'treasury incidents are evidence and are never deleted'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.acknowledged_at IS NOT NULL THEN
        RAISE EXCEPTION 'treasury incident % is already acknowledged', OLD.id
            USING ERRCODE = '55000';
    END IF;
    IF NEW.acknowledged_at IS NULL
       OR (NEW.id, NEW.blockchain_id, NEW.chain_transaction_id, NEW.wallet_id, NEW.chain_asset_id,
           NEW.amount, NEW.kind, NEW.detected_at)
          IS DISTINCT FROM
          (OLD.id, OLD.blockchain_id, OLD.chain_transaction_id, OLD.wallet_id, OLD.chain_asset_id,
           OLD.amount, OLD.kind, OLD.detected_at) THEN
        RAISE EXCEPTION 'a treasury incident may only be acknowledged'
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.protect_treasury_incident_acknowledgement() IS
    'Rule: a treasury incident is never deleted and changes only by being acknowledged, once. Mechanism: re-check '
    'only, before the update or delete. Without it: evidence of money that moved outside the gateway could be '
    'erased.';

REVOKE ALL ON FUNCTION public.protect_treasury_incident_acknowledgement() FROM PUBLIC;

-- Rule: a treasury incident is never deleted and changes only by being acknowledged, once.
-- Mechanism: re-check only: BEFORE DELETE or UPDATE row trigger running protect_treasury_incident_acknowledgement.
-- Without it: evidence of money that moved outside the gateway could be erased.
CREATE OR REPLACE TRIGGER treasury_incidents_acknowledgement_guard BEFORE DELETE OR UPDATE ON public.treasury_incidents FOR EACH ROW EXECUTE FUNCTION public.protect_treasury_incident_acknowledgement();
COMMENT ON TRIGGER treasury_incidents_acknowledgement_guard ON public.treasury_incidents IS
    'Rule: a treasury incident is never deleted and changes only by being acknowledged, once. Mechanism: re-check '
    'only: BEFORE DELETE or UPDATE row trigger running protect_treasury_incident_acknowledgement. Without it: '
    'evidence of money that moved outside the gateway could be erased.';
