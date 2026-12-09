-- Rule: a reorg posting link names an append-only reversal of this case's settlement on its fenced account, or the
--   re-debit of its exact orphan reversal.
-- Mechanism: re-check only, before the insert.
-- Without it: a reorg's compensation could reverse the wrong posting or account.
CREATE OR REPLACE FUNCTION public.validate_new_outbound_canonical_reorg_posting_link() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
DECLARE
    case_status text;
    case_withdrawal UUID;
    case_blockchain UUID;
    posting_blockchain UUID;
    posting_account UUID;
    posting_direction text;
    posting_role text;
    posting_source text;
    reversed_posting_id UUID;
    original_withdrawal UUID;
    original_account UUID;
    original_role text;
BEGIN
    SELECT reorg.status, reorg.withdrawal_id, reorg.blockchain_id
      INTO case_status, case_withdrawal, case_blockchain
      FROM public.outbound_canonical_reorg_cases reorg
     WHERE reorg.id = NEW.case_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'posting link requires an unresolved canonical reorg case'
            USING ERRCODE = '23514';
    END IF;

    SELECT posting.blockchain_id, posting.ledger_account_id, posting.direction, posting.role, posting.source_type, posting.reverses_posting_id
      INTO posting_blockchain, posting_account, posting_direction, posting_role, posting_source, reversed_posting_id
      FROM public.ledger_postings posting
     WHERE posting.id = NEW.posting_id;
    IF NOT FOUND OR posting_blockchain IS DISTINCT FROM case_blockchain OR
       posting_role <> 'reversal' OR posting_source <> 'reversal' OR
       reversed_posting_id IS NULL THEN
        RAISE EXCEPTION 'canonical reorg posting link requires a matching append-only reversal posting'
            USING ERRCODE = '23514';
    END IF;

    IF NEW.role = 'orphan_reversal' THEN
        IF case_status <> 'open' OR posting_direction <> 'credit' THEN
            RAISE EXCEPTION 'orphan reversal link requires an open case and an exact credit reversal'
                USING ERRCODE = '23514';
        END IF;
        WITH RECURSIVE posting_chain AS (
            SELECT posting.id, posting.reverses_posting_id, posting.withdrawal_id,
                   posting.ledger_account_id,
                   posting.blockchain_id, posting.role, posting.source_type
              FROM public.ledger_postings posting
             WHERE posting.id = reversed_posting_id
            UNION ALL
            SELECT parent.id, parent.reverses_posting_id, parent.withdrawal_id,
                   parent.ledger_account_id,
                   parent.blockchain_id, parent.role, parent.source_type
              FROM public.ledger_postings parent
              JOIN posting_chain child ON child.reverses_posting_id = parent.id
        )
        SELECT root.withdrawal_id, root.ledger_account_id, root.role
          INTO original_withdrawal, original_account, original_role
          FROM posting_chain root
         WHERE root.reverses_posting_id IS NULL
           AND root.source_type = 'withdrawal_settlement'
           AND root.role IN ('principal', 'network_fee', 'rent')
           AND root.blockchain_id = case_blockchain;
        -- 'rent' is the POSTING's word for what the reservation called
        -- 'account_rent'. The two spellings were chosen independently and
        -- both are enforced by CHECKs of their own, so the fence lookup
        -- translates rather than assuming they agree.
        IF NOT FOUND OR original_withdrawal IS DISTINCT FROM case_withdrawal OR
           original_account IS DISTINCT FROM posting_account OR NOT EXISTS (
               SELECT 1
                 FROM public.outbound_canonical_reorg_account_fences fence
                WHERE fence.case_id = NEW.case_id
                  AND fence.ledger_account_id = posting_account
                  AND fence.purpose = CASE original_role
                                        WHEN 'rent' THEN 'account_rent'
                                        ELSE original_role
                                      END
           ) THEN
            RAISE EXCEPTION 'orphan reversal must invert this withdrawal settlement on its fenced account'
                USING ERRCODE = '23514';
        END IF;
    ELSE
        IF case_status <> 'reappeared' OR posting_direction <> 'debit' OR NOT EXISTS (
            SELECT 1
              FROM public.outbound_canonical_reorg_posting_links orphan_link
             WHERE orphan_link.case_id = NEW.case_id
               AND orphan_link.posting_id = reversed_posting_id
               AND orphan_link.role = 'orphan_reversal'
        ) THEN
            RAISE EXCEPTION 'reappearance re-debit must reverse this case''s exact orphan reversal'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.validate_new_outbound_canonical_reorg_posting_link() IS
    'Rule: a reorg posting link names an append-only reversal of this case''s settlement on its fenced account, or '
    'the re-debit of its exact orphan reversal. Mechanism: re-check only, before the insert. Without it: a reorg''s'
    ' compensation could reverse the wrong posting or account.';

REVOKE ALL ON FUNCTION public.validate_new_outbound_canonical_reorg_posting_link() FROM PUBLIC;
GRANT ALL ON FUNCTION public.validate_new_outbound_canonical_reorg_posting_link() TO fiatless_runtime;

-- Rule: a reorg posting link names an append-only reversal of this case's settlement on its fenced account, or the
--   re-debit of its exact orphan reversal.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_new_outbound_canonical_reorg_posting_link.
-- Without it: a reorg's compensation could reverse the wrong posting or account.
CREATE OR REPLACE TRIGGER outbound_canonical_reorg_posting_links_insert_guard BEFORE INSERT ON public.outbound_canonical_reorg_posting_links FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_canonical_reorg_posting_link();
COMMENT ON TRIGGER outbound_canonical_reorg_posting_links_insert_guard ON public.outbound_canonical_reorg_posting_links IS
    'Rule: a reorg posting link names an append-only reversal of this case''s settlement on its fenced account, or '
    'the re-debit of its exact orphan reversal. Mechanism: re-check only: BEFORE INSERT row trigger running '
    'validate_new_outbound_canonical_reorg_posting_link. Without it: a reorg''s compensation could reverse the '
    'wrong posting or account.';
