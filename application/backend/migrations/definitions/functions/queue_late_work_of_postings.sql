-- Rule: a new posting queues the customer address it moved, root chain effect first, for the late pass.
-- Mechanism: kept total, per statement on ledger_postings.
-- Without it: work that waits on an address's postings would never run.
CREATE OR REPLACE FUNCTION public.queue_late_work_of_postings() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    WITH RECURSIVE root AS (
        SELECT posting.chain_effect_id, posting.reverses_posting_id, 0 AS depth
          FROM inserted AS posting
         WHERE posting.chain_effect_id IS NOT NULL OR posting.reverses_posting_id IS NOT NULL
        UNION ALL
        SELECT parent.chain_effect_id, parent.reverses_posting_id, root.depth + 1
          FROM root
          JOIN public.ledger_postings AS parent ON parent.id = root.reverses_posting_id
         WHERE root.chain_effect_id IS NULL AND root.depth < 64
    )
    INSERT INTO public.late_work_addresses AS tracked (blockchain_id, chain_asset_id, address)
    SELECT DISTINCT effect.blockchain_id, effect.chain_asset_id, effect.address
      FROM root
      JOIN public.chain_effects AS effect ON effect.id = root.chain_effect_id
     WHERE NOT EXISTS (
         SELECT 1 FROM public.treasury_funding_networks AS treasury
          WHERE treasury.blockchain_id = effect.blockchain_id AND treasury.address = effect.address)
     ORDER BY 1, 2, 3
    ON CONFLICT (blockchain_id, chain_asset_id, address) DO UPDATE SET generation = gen_random_uuid();
    RETURN NULL;
END;
$$;

COMMENT ON FUNCTION public.queue_late_work_of_postings() IS
    'Rule: a new posting queues the customer address it moved, root chain effect first, for the late pass. '
    'Mechanism: kept total, per statement on ledger_postings. Without it: work that waits on an address''s postings'
    ' would never run.';

REVOKE ALL ON FUNCTION public.queue_late_work_of_postings() FROM PUBLIC;

-- Rule: a new posting queues the customer address it moved, root chain effect first, for the late pass.
-- Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_postings.
-- Without it: work that waits on an address's postings would never run.
CREATE OR REPLACE TRIGGER ledger_postings_queue_late_work AFTER INSERT ON public.ledger_postings REFERENCING NEW TABLE AS inserted FOR EACH STATEMENT EXECUTE FUNCTION public.queue_late_work_of_postings();
COMMENT ON TRIGGER ledger_postings_queue_late_work ON public.ledger_postings IS
    'Rule: a new posting queues the customer address it moved, root chain effect first, for the late pass. '
    'Mechanism: kept total: AFTER INSERT statement trigger running queue_late_work_of_postings. Without it: work '
    'that waits on an address''s postings would never run.';
