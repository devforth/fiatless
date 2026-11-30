BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $guard$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'this migration must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$guard$;

-- Only a payout's transaction is a withdrawal; a sweep's or a gas top-up's is seen through the 'sweep' role.
CREATE OR REPLACE FUNCTION public.validate_withdrawal_confirmation_project_link()
 RETURNS trigger
 LANGUAGE plpgsql
AS $function$
DECLARE
    linked_hash TEXT;
    linked_state VARCHAR(16);
    linked_succeeded BOOLEAN;
    linked_namespace TEXT;
BEGIN
    IF NEW.status NOT IN ('confirming', 'confirmed') THEN
        RETURN NEW;
    END IF;

    SELECT transaction.tx_hash, transaction.state, transaction.succeeded, identity.namespace
      INTO linked_hash, linked_state, linked_succeeded, linked_namespace
      FROM chain_transactions transaction
      LEFT JOIN public.chain_runtime_identities identity
        ON identity.blockchain_id = transaction.blockchain_id
     WHERE transaction.id = NEW.chain_transaction_id
       AND transaction.blockchain_id = NEW.blockchain_id;

    IF NOT FOUND OR linked_hash IS DISTINCT FROM NEW.tx_hash THEN
        RAISE EXCEPTION 'withdrawal transaction hash differs from linked chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND linked_state <> 'confirmed' THEN
        RAISE EXCEPTION 'confirmed withdrawal requires a confirmed chain transaction'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status = 'confirmed' AND linked_namespace = 'eip155' AND
       linked_succeeded IS DISTINCT FROM TRUE THEN
        RAISE EXCEPTION 'confirmed EVM withdrawal requires a successful receipt outcome'
            USING ERRCODE = '23514';
    END IF;
    IF NOT EXISTS (
        SELECT 1
          FROM project_chain_transaction_roles visibility
         WHERE visibility.chain_transaction_id = NEW.chain_transaction_id
           AND visibility.blockchain_id = NEW.blockchain_id
           AND visibility.role = CASE WHEN NEW.kind = 'payout' THEN 'withdrawal' ELSE 'sweep' END
    ) THEN
        RAISE EXCEPTION 'withdrawal transaction has no visibility row with the % role',
            CASE WHEN NEW.kind = 'payout' THEN 'withdrawal' ELSE 'sweep' END
            USING ERRCODE = '23514', CONSTRAINT = 'withdrawal_seen_in_its_kinds_role';
    END IF;
    RETURN NEW;
END;
$function$;

COMMIT;
