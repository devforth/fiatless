-- Rule: webhook_delivery_totals counts each delivery that reaches an end.
-- Mechanism: kept total, in one of sixteen slots per status, so concurrent ends do not queue on one row.
-- Without it: the delivery counts the metrics read would drift.
CREATE OR REPLACE FUNCTION public.count_ended_webhook_delivery() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    INSERT INTO public.webhook_delivery_totals AS counted (status, slot, total)
    VALUES (NEW.status, pg_backend_pid() % 16, 1)
    ON CONFLICT (status, slot) DO UPDATE SET total = counted.total + 1;
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.count_ended_webhook_delivery() IS
    'Rule: webhook_delivery_totals counts each delivery that reaches an end. Mechanism: kept total, in one of '
    'sixteen slots per status, so concurrent ends do not queue on one row. Without it: the delivery counts the '
    'metrics read would drift.';

REVOKE ALL ON FUNCTION public.count_ended_webhook_delivery() FROM PUBLIC;

-- Rule: webhook_delivery_totals counts each delivery that reaches an end.
-- Mechanism: kept total: AFTER UPDATE OF status row trigger, when ((((old.status)::text IS DISTINCT FROM
--   (new.status)::text) AND ((new.status)::text = ANY (ARRAY['failed'::text, 'superseded'::text])))), running
--   count_ended_webhook_delivery.
-- Without it: the delivery counts the metrics read would drift.
CREATE OR REPLACE TRIGGER webhook_deliveries_ended_total AFTER UPDATE OF status ON public.webhook_deliveries FOR EACH ROW WHEN ((((old.status)::text IS DISTINCT FROM (new.status)::text) AND ((new.status)::text = ANY (ARRAY['failed'::text, 'superseded'::text])))) EXECUTE FUNCTION public.count_ended_webhook_delivery();
COMMENT ON TRIGGER webhook_deliveries_ended_total ON public.webhook_deliveries IS
    'Rule: webhook_delivery_totals counts each delivery that reaches an end. Mechanism: kept total: AFTER UPDATE OF'
    ' status row trigger, when ((((old.status)::text IS DISTINCT FROM (new.status)::text) AND ((new.status)::text ='
    ' ANY (ARRAY[''failed''::text, ''superseded''::text])))), running count_ended_webhook_delivery. Without it: the'
    ' delivery counts the metrics read would drift.';
