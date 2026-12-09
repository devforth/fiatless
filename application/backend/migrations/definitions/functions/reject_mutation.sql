-- Rule: rows of an append-only table never change or go; the trigger names the refusal.
-- Mechanism: reject, before the update or delete, with the message its trigger passes.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE FUNCTION public.reject_mutation() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    AS $$
BEGIN
    RAISE EXCEPTION '%', TG_ARGV[0]
        USING ERRCODE = '55000';
END;
$$;

COMMENT ON FUNCTION public.reject_mutation() IS
    'Rule: rows of an append-only table never change or go; the trigger names the refusal. Mechanism: reject, '
    'before the update or delete, with the message its trigger passes. Without it: evidence the gateway keeps, such'
    ' as postings, intents and audit events, could be rewritten.';

REVOKE ALL ON FUNCTION public.reject_mutation() FROM PUBLIC;

-- Rule: asset allowlist revisions are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER asset_allowlist_revisions_immutable BEFORE DELETE OR UPDATE ON public.asset_allowlist_revisions FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('asset allowlist revisions are immutable');
COMMENT ON TRIGGER asset_allowlist_revisions_immutable ON public.asset_allowlist_revisions IS
    'Rule: asset allowlist revisions are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row trigger running '
    'reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit events, could be '
    'rewritten.';

-- Rule: audit events are append-only.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER audit_events_append_only BEFORE DELETE OR UPDATE ON public.audit_events FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('audit events are append-only');
COMMENT ON TRIGGER audit_events_append_only ON public.audit_events IS
    'Rule: audit events are append-only. Mechanism: reject: BEFORE DELETE or UPDATE row trigger running '
    'reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit events, could be '
    'rewritten.';

-- Rule: Bitcoin sweep intents are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER bitcoin_sweep_intents_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_sweep_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('Bitcoin sweep intents are immutable');
COMMENT ON TRIGGER bitcoin_sweep_intents_immutable ON public.bitcoin_sweep_intents IS
    'Rule: Bitcoin sweep intents are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row trigger running '
    'reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit events, could be '
    'rewritten.';

-- Rule: Bitcoin sweep transaction links are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER bitcoin_sweep_transaction_links_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_sweep_transaction_links FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('Bitcoin sweep transaction links are immutable');
COMMENT ON TRIGGER bitcoin_sweep_transaction_links_immutable ON public.bitcoin_sweep_transaction_links IS
    'Rule: Bitcoin sweep transaction links are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row trigger '
    'running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit events, '
    'could be rewritten.';

-- Rule: Bitcoin transaction intents are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER bitcoin_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('Bitcoin transaction intents are immutable');
COMMENT ON TRIGGER bitcoin_transaction_intents_immutable ON public.bitcoin_transaction_intents IS
    'Rule: Bitcoin transaction intents are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row trigger '
    'running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit events, '
    'could be rewritten.';

-- Rule: chain runtime identities are immutable; insert an explicit binding before activation.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER chain_runtime_identities_immutable BEFORE DELETE OR UPDATE ON public.chain_runtime_identities FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('chain runtime identities are immutable; insert an explicit binding before activation');
COMMENT ON TRIGGER chain_runtime_identities_immutable ON public.chain_runtime_identities IS
    'Rule: chain runtime identities are immutable; insert an explicit binding before activation. Mechanism: reject:'
    ' BEFORE DELETE or UPDATE row trigger running reject_mutation. Without it: evidence the gateway keeps, such as '
    'postings, intents and audit events, could be rewritten.';

-- Rule: confirmation policies are immutable; create a new version.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER confirmation_policies_immutable BEFORE DELETE OR UPDATE ON public.confirmation_policies FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('confirmation policies are immutable; create a new version');
COMMENT ON TRIGGER confirmation_policies_immutable ON public.confirmation_policies IS
    'Rule: confirmation policies are immutable; create a new version. Mechanism: reject: BEFORE DELETE or UPDATE '
    'row trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and '
    'audit events, could be rewritten.';

-- Rule: requested deposit assets are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER deposit_wallet_requested_assets_immutable BEFORE DELETE OR UPDATE ON public.deposit_wallet_requested_assets FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('requested deposit assets are immutable');
COMMENT ON TRIGGER deposit_wallet_requested_assets_immutable ON public.deposit_wallet_requested_assets IS
    'Rule: requested deposit assets are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row trigger running '
    'reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit events, could be '
    'rewritten.';

-- Rule: EVM fee policies are immutable; write the next revision.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER evm_fee_policies_immutable BEFORE DELETE OR UPDATE ON public.evm_fee_policies FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('EVM fee policies are immutable; write the next revision');
COMMENT ON TRIGGER evm_fee_policies_immutable ON public.evm_fee_policies IS
    'Rule: EVM fee policies are immutable; write the next revision. Mechanism: reject: BEFORE DELETE or UPDATE row '
    'trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit '
    'events, could be rewritten.';

-- Rule: history backfill job asset snapshots are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER history_backfill_job_assets_immutable BEFORE DELETE OR UPDATE ON public.history_backfill_job_assets FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('history backfill job asset snapshots are immutable');
COMMENT ON TRIGGER history_backfill_job_assets_immutable ON public.history_backfill_job_assets IS
    'Rule: history backfill job asset snapshots are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row '
    'trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit '
    'events, could be rewritten.';

-- Rule: ledger transaction visibility links are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER ledger_chain_transaction_roles_immutable BEFORE DELETE OR UPDATE ON public.ledger_chain_transaction_roles FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('ledger transaction visibility links are immutable');
COMMENT ON TRIGGER ledger_chain_transaction_roles_immutable ON public.ledger_chain_transaction_roles IS
    'Rule: ledger transaction visibility links are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row '
    'trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit '
    'events, could be rewritten.';

-- Rule: ledger postings are append-only.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER ledger_postings_append_only BEFORE DELETE OR UPDATE ON public.ledger_postings FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('ledger postings are append-only');
COMMENT ON TRIGGER ledger_postings_append_only ON public.ledger_postings IS
    'Rule: ledger postings are append-only. Mechanism: reject: BEFORE DELETE or UPDATE row trigger running '
    'reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit events, could be '
    'rewritten.';

-- Rule: outbound canonical reorg ownership links are append-only.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER outbound_canonical_reorg_account_fences_append_only BEFORE DELETE OR UPDATE ON public.outbound_canonical_reorg_account_fences FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('outbound canonical reorg ownership links are append-only');
COMMENT ON TRIGGER outbound_canonical_reorg_account_fences_append_only ON public.outbound_canonical_reorg_account_fences IS
    'Rule: outbound canonical reorg ownership links are append-only. Mechanism: reject: BEFORE DELETE or UPDATE row'
    ' trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit '
    'events, could be rewritten.';

-- Rule: outbound canonical reorg ownership links are append-only.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER outbound_canonical_reorg_posting_links_append_only BEFORE DELETE OR UPDATE ON public.outbound_canonical_reorg_posting_links FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('outbound canonical reorg ownership links are append-only');
COMMENT ON TRIGGER outbound_canonical_reorg_posting_links_append_only ON public.outbound_canonical_reorg_posting_links IS
    'Rule: outbound canonical reorg ownership links are append-only. Mechanism: reject: BEFORE DELETE or UPDATE row'
    ' trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit '
    'events, could be rewritten.';

-- Rule: signed transaction identity and bytes are immutable.
-- Mechanism: reject: BEFORE DELETE or UPDATE row trigger running reject_mutation.
-- Without it: evidence the gateway keeps, such as postings, intents and audit events, could be rewritten.
CREATE OR REPLACE TRIGGER signed_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('signed transaction identity and bytes are immutable');
COMMENT ON TRIGGER signed_transaction_intents_immutable ON public.signed_transaction_intents IS
    'Rule: signed transaction identity and bytes are immutable. Mechanism: reject: BEFORE DELETE or UPDATE row '
    'trigger running reject_mutation. Without it: evidence the gateway keeps, such as postings, intents and audit '
    'events, could be rewritten.';
