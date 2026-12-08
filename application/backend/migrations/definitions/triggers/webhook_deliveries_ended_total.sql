-- Rule: webhook_delivery_totals counts each delivery that reaches an end.
-- Mechanism: kept total: AFTER UPDATE OF status row trigger, when ((((old.status)::text IS DISTINCT FROM
--   (new.status)::text) AND ((new.status)::text = ANY (ARRAY['failed'::text, 'superseded'::text])))), running
--   count_ended_webhook_delivery.
-- Without it: the delivery counts the metrics read would drift.
CREATE TRIGGER webhook_deliveries_ended_total AFTER UPDATE OF status ON public.webhook_deliveries FOR EACH ROW WHEN ((((old.status)::text IS DISTINCT FROM (new.status)::text) AND ((new.status)::text = ANY (ARRAY['failed'::text, 'superseded'::text])))) EXECUTE FUNCTION public.count_ended_webhook_delivery();
COMMENT ON TRIGGER webhook_deliveries_ended_total ON public.webhook_deliveries IS
    'Rule: webhook_delivery_totals counts each delivery that reaches an end. Mechanism: kept total: AFTER UPDATE OF'
    ' status row trigger, when ((((old.status)::text IS DISTINCT FROM (new.status)::text) AND ((new.status)::text ='
    ' ANY (ARRAY[''failed''::text, ''superseded''::text])))), running count_ended_webhook_delivery. Without it: the'
    ' delivery counts the metrics read would drift.';
