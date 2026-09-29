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

-- A consolidation's coins go back only once none of its versions can land. A withdrawal's never do.
CREATE OR REPLACE FUNCTION public.reject_release_of_signed_bitcoin_reservation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    signed_intent UUID;
BEGIN
    IF NEW.status <> 'released' OR OLD.status = 'released' THEN
        RETURN NEW;
    END IF;
    SELECT intent.signed_transaction_intent_id INTO signed_intent
      FROM public.bitcoin_transaction_intents AS intent
     WHERE intent.reservation_id = NEW.id
     LIMIT 1;
    IF FOUND THEN
        RAISE EXCEPTION
            'bitcoin reservation % was signed by intent % and cannot be released; a signed Bitcoin transaction never expires, so the coins must be observed spent and the reservation consumed instead',
            NEW.id, signed_intent
            USING ERRCODE = '55000';
    END IF;
    SELECT sweep_intent.id INTO signed_intent
      FROM public.bitcoin_sweep_intents AS sweep_intent
     WHERE sweep_intent.reservation_id = NEW.id
     LIMIT 1;
    IF FOUND AND NOT (
        -- Every version was handed to a node and refused, so no node holds its bytes.
        NOT EXISTS (
            SELECT 1 FROM public.bitcoin_sweep_intents AS version
             WHERE version.reservation_id = NEW.id
               AND (NOT EXISTS (SELECT 1 FROM public.bitcoin_sweep_broadcast_attempts AS sent
                                 WHERE sent.sweep_intent_id = version.id)
                    OR EXISTS (SELECT 1 FROM public.bitcoin_sweep_broadcast_attempts AS sent
                                WHERE sent.sweep_intent_id = version.id AND sent.status <> 'rejected')))
        -- Or a coin every version spends went to another transaction, so none can confirm.
        OR EXISTS (
            SELECT 1 FROM public.bitcoin_utxos AS coin
             WHERE coin.spent_by_reservation_id = NEW.id
               AND NOT EXISTS (SELECT 1 FROM public.bitcoin_sweep_intents AS version
                                WHERE version.reservation_id = NEW.id
                                  AND version.txid = coin.spent_by_txid))
    ) THEN
        RAISE EXCEPTION
            'bitcoin reservation % was signed by sweep intent % and cannot be released while a version it signed may still land',
            NEW.id, signed_intent
            USING ERRCODE = '55000';
    END IF;
    RETURN NEW;
END;
$$;

-- A resend of the same bytes is its own attempt; one send of a version is open at a time.
ALTER TABLE ONLY public.bitcoin_sweep_broadcast_attempts
    DROP CONSTRAINT uq_bitcoin_sweep_broadcast_attempts_intent;
CREATE INDEX idx_bitcoin_sweep_broadcast_attempts_intent
    ON public.bitcoin_sweep_broadcast_attempts USING btree (sweep_intent_id, started_at);
CREATE UNIQUE INDEX uq_bitcoin_sweep_broadcast_attempts_open
    ON public.bitcoin_sweep_broadcast_attempts USING btree (sweep_intent_id)
    WHERE ((status)::text = 'started'::text);
COMMENT ON TABLE public.bitcoin_sweep_broadcast_attempts IS 'Every fenced consolidation send, opened before the bytes reach a node so a crash is recoverable by exact evidence; a resend of the same bytes is its own row.';

COMMIT;
