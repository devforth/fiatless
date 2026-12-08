-- Rule: a reorg posting link names an append-only reversal of this case's settlement on its fenced account, or the
--   re-debit of its exact orphan reversal.
-- Mechanism: re-check only: BEFORE INSERT row trigger running validate_new_outbound_canonical_reorg_posting_link.
-- Without it: a reorg's compensation could reverse the wrong posting or account.
CREATE TRIGGER outbound_canonical_reorg_posting_links_insert_guard BEFORE INSERT ON public.outbound_canonical_reorg_posting_links FOR EACH ROW EXECUTE FUNCTION public.validate_new_outbound_canonical_reorg_posting_link();
COMMENT ON TRIGGER outbound_canonical_reorg_posting_links_insert_guard ON public.outbound_canonical_reorg_posting_links IS
    'Rule: a reorg posting link names an append-only reversal of this case''s settlement on its fenced account, or '
    'the re-debit of its exact orphan reversal. Mechanism: re-check only: BEFORE INSERT row trigger running '
    'validate_new_outbound_canonical_reorg_posting_link. Without it: a reorg''s compensation could reverse the '
    'wrong posting or account.';
