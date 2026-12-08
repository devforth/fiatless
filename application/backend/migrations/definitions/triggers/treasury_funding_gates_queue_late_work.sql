-- Rule: a treasury funding gate queues the confirmed, unposted transactions at the treasury address in its asset.
-- Mechanism: kept total: AFTER INSERT row trigger running queue_late_work_of_gate.
-- Without it: treasury deposits waiting on the gate would stay unposted.
CREATE TRIGGER treasury_funding_gates_queue_late_work AFTER INSERT ON public.treasury_funding_gates FOR EACH ROW EXECUTE FUNCTION public.queue_late_work_of_gate();
COMMENT ON TRIGGER treasury_funding_gates_queue_late_work ON public.treasury_funding_gates IS
    'Rule: a treasury funding gate queues the confirmed, unposted transactions at the treasury address in its '
    'asset. Mechanism: kept total: AFTER INSERT row trigger running queue_late_work_of_gate. Without it: treasury '
    'deposits waiting on the gate would stay unposted.';
