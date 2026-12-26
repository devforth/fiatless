-- Rule: a row, or the columns of it a trigger compares, never changes or goes; the trigger names the refusal.
-- Mechanism: reject, before the update or delete, with the message its trigger passes. A rule that needs only the old
--   and the new row is a trigger of this function with the comparison in its WHEN.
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

REVOKE ALL ON FUNCTION public.reject_mutation() FROM PUBLIC;

CREATE OR REPLACE TRIGGER asset_allowlist_revisions_immutable BEFORE DELETE OR UPDATE ON public.asset_allowlist_revisions FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('asset allowlist revisions are immutable');

CREATE OR REPLACE TRIGGER audit_events_append_only BEFORE DELETE OR UPDATE ON public.audit_events FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('audit events are append-only');

CREATE OR REPLACE TRIGGER bitcoin_sweep_intents_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_sweep_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('Bitcoin sweep intents are immutable');

CREATE OR REPLACE TRIGGER bitcoin_sweep_transaction_links_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_sweep_transaction_links FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('Bitcoin sweep transaction links are immutable');

CREATE OR REPLACE TRIGGER bitcoin_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.bitcoin_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('Bitcoin transaction intents are immutable');

-- Without it: addresses and hashes stored under one codec would be read under another.
CREATE OR REPLACE TRIGGER blockchains_codec_identity_immutable
    BEFORE UPDATE ON public.blockchains
    FOR EACH ROW WHEN ((NEW.id, NEW.chain_id, NEW.network) IS DISTINCT FROM (OLD.id, OLD.chain_id, OLD.network))
    EXECUTE FUNCTION public.reject_mutation('blockchain codec identity is immutable');

-- Without it: postings and holds would point at an asset that changed under them.
CREATE OR REPLACE TRIGGER chain_assets_identity_immutable
    BEFORE UPDATE ON public.chain_assets
    FOR EACH ROW WHEN (
        (NEW.id, NEW.blockchain_id, NEW.asset_key, NEW.standard, NEW.amount_model, NEW.decimals, NEW.identity,
         NEW.registered_revision, NEW.coin_id, NEW.created_at)
        IS DISTINCT FROM
        (OLD.id, OLD.blockchain_id, OLD.asset_key, OLD.standard, OLD.amount_model, OLD.decimals, OLD.identity,
         OLD.registered_revision, OLD.coin_id, OLD.created_at))
    EXECUTE FUNCTION public.reject_mutation('chain asset identity is immutable');

-- Without it: postings and holds would lose their asset.
CREATE OR REPLACE TRIGGER chain_assets_never_deleted BEFORE DELETE ON public.chain_assets FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('chain asset identity is immutable');

CREATE OR REPLACE TRIGGER chain_runtime_identities_immutable BEFORE DELETE OR UPDATE ON public.chain_runtime_identities FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('chain runtime identities are immutable; insert an explicit binding before activation');

-- Only a reverted transaction that lands again gets another outcome.
-- Without it: a failed payout could later read as successful, or the reverse.
CREATE OR REPLACE TRIGGER chain_transactions_receipt_outcome_guard
    BEFORE UPDATE ON public.chain_transactions
    FOR EACH ROW WHEN (
        OLD.succeeded IS NOT NULL AND NEW.succeeded IS DISTINCT FROM OLD.succeeded AND NOT (
            OLD.state = 'reverted' AND NEW.state = 'detected' AND
            NEW.succeeded IS NOT NULL AND NEW.inclusion_block_hash IS NOT NULL))
    EXECUTE FUNCTION public.reject_mutation('known chain transaction receipt outcome is immutable');

-- It stands after chain_transactions' trigger, in the order the scanner locks the two tables.
-- Without it: the kept balances and movements, which count an effect once as it is written, would miss the edit, and a
--   payout's transfer, read by its raw amount, could be rewritten.
CREATE OR REPLACE TRIGGER chain_effects_immutable
    BEFORE DELETE OR UPDATE OF id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount,
        raw_amount, kind, metadata ON public.chain_effects
    FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('a chain effect never changes; only its wallet is named later');

-- Without it: addresses and hashes stored under one codec would be read under another.
CREATE OR REPLACE TRIGGER chains_codec_identity_immutable
    BEFORE UPDATE ON public.chains
    FOR EACH ROW WHEN ((NEW.id, NEW.code) IS DISTINCT FROM (OLD.id, OLD.code))
    EXECUTE FUNCTION public.reject_mutation('chain codec identity is immutable');

CREATE OR REPLACE TRIGGER confirmation_policies_immutable BEFORE DELETE OR UPDATE ON public.confirmation_policies FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('confirmation policies are immutable; create a new version');

-- Without it: a deposit address could be moved to another merchant reference or customer.
CREATE OR REPLACE TRIGGER deposit_wallets_identity_guard
    BEFORE UPDATE ON public.deposit_wallets
    FOR EACH ROW WHEN (
        (NEW.id, NEW.blockchain_id, NEW.external_id, NEW.requested_by, NEW.created_at, NEW.wallet_id, NEW.address,
         NEW.actual_address_type)
        IS DISTINCT FROM
        (OLD.id, OLD.blockchain_id, OLD.external_id, OLD.requested_by, OLD.created_at, OLD.wallet_id, OLD.address,
         OLD.actual_address_type))
    EXECUTE FUNCTION public.reject_mutation('deposit wallet identity is immutable');

-- Without it: a nonce could be allocated twice after the state stepped back: the key on allocations does not see one a
--   gap fill or another wallet used.
CREATE OR REPLACE TRIGGER evm_account_nonce_states_identity_guard
    BEFORE UPDATE ON public.evm_account_nonce_states
    FOR EACH ROW WHEN (
        (NEW.id, NEW.blockchain_id, NEW.address, NEW.created_at)
        IS DISTINCT FROM
        (OLD.id, OLD.blockchain_id, OLD.address, OLD.created_at) OR
        NEW.next_nonce < OLD.next_nonce)
    EXECUTE FUNCTION public.reject_mutation('an EVM nonce state keeps its identity and its next nonce never moves back');

CREATE OR REPLACE TRIGGER evm_account_nonce_states_never_deleted BEFORE DELETE ON public.evm_account_nonce_states FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('EVM nonce state cannot be deleted while allocations may exist');

CREATE OR REPLACE TRIGGER evm_fee_policies_immutable BEFORE DELETE OR UPDATE ON public.evm_fee_policies FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('EVM fee policies are immutable; write the next revision');

CREATE OR REPLACE TRIGGER history_backfill_job_assets_immutable BEFORE DELETE OR UPDATE ON public.history_backfill_job_assets FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('history backfill job asset snapshots are immutable');

-- Without it: a history walk could change the range it promised to cover.
CREATE OR REPLACE TRIGGER history_backfill_jobs_identity_immutable
    BEFORE UPDATE ON public.history_backfill_jobs
    FOR EACH ROW WHEN (
        OLD.status IN ('completed', 'failed', 'cancelled') OR
        (NEW.id, NEW.wallet_id, NEW.blockchain_id, NEW.provider, NEW.stream, NEW.generation, NEW.allowlist_revision,
         NEW.frozen_upper_boundary, NEW.created_at)
        IS DISTINCT FROM
        (OLD.id, OLD.wallet_id, OLD.blockchain_id, OLD.provider, OLD.stream, OLD.generation, OLD.allowlist_revision,
         OLD.frozen_upper_boundary, OLD.created_at))
    EXECUTE FUNCTION public.reject_mutation('a history backfill job keeps its identity and upper boundary, and never changes once it ended; create a new generation');

-- Without it: the postings of an account could lose it.
CREATE OR REPLACE TRIGGER ledger_accounts_identity_guard
    BEFORE UPDATE ON public.ledger_accounts
    FOR EACH ROW WHEN (
        (NEW.id, NEW.blockchain_id, NEW.chain_asset_id, NEW.created_at)
        IS DISTINCT FROM
        (OLD.id, OLD.blockchain_id, OLD.chain_asset_id, OLD.created_at))
    EXECUTE FUNCTION public.reject_mutation('ledger account identity is immutable');

CREATE OR REPLACE TRIGGER ledger_accounts_never_deleted BEFORE DELETE ON public.ledger_accounts FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('ledger accounts cannot be deleted');

CREATE OR REPLACE TRIGGER ledger_chain_transaction_roles_immutable BEFORE DELETE OR UPDATE ON public.ledger_chain_transaction_roles FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('ledger transaction visibility links are immutable');

CREATE OR REPLACE TRIGGER ledger_postings_append_only BEFORE DELETE OR UPDATE ON public.ledger_postings FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('ledger postings are append-only');

CREATE OR REPLACE TRIGGER signed_transaction_intents_immutable BEFORE DELETE OR UPDATE ON public.signed_transaction_intents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('signed transaction identity and bytes are immutable');

-- Without it: evidence of money that moved outside the gateway could be erased.
CREATE OR REPLACE TRIGGER treasury_incidents_acknowledgement_guard
    BEFORE UPDATE ON public.treasury_incidents
    FOR EACH ROW WHEN (
        OLD.acknowledged_at IS NOT NULL OR NEW.acknowledged_at IS NULL OR
        (NEW.id, NEW.blockchain_id, NEW.chain_transaction_id, NEW.wallet_id, NEW.chain_asset_id, NEW.amount, NEW.kind,
         NEW.detected_at)
        IS DISTINCT FROM
        (OLD.id, OLD.blockchain_id, OLD.chain_transaction_id, OLD.wallet_id, OLD.chain_asset_id, OLD.amount, OLD.kind,
         OLD.detected_at))
    EXECUTE FUNCTION public.reject_mutation('a treasury incident may only be acknowledged, once');

CREATE OR REPLACE TRIGGER treasury_incidents_never_deleted BEFORE DELETE ON public.treasury_incidents FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('treasury incidents are evidence and are never deleted');

-- Without it: an old secret could sign deliveries again, or a disabled URL receive them.
CREATE OR REPLACE TRIGGER webhook_endpoints_identity_guard
    BEFORE UPDATE ON public.webhook_endpoints
    FOR EACH ROW WHEN (
        (NEW.id, NEW.url, NEW.created_at) IS DISTINCT FROM (OLD.id, OLD.url, OLD.created_at) OR
        (OLD.status = 'disabled' AND NEW.status <> 'disabled') OR
        NEW.secret_version < OLD.secret_version OR NEW.updated_at < OLD.updated_at)
    EXECUTE FUNCTION public.reject_mutation('a webhook endpoint keeps its identity and newest secret; a disabled webhook endpoint stays disabled');

-- Without it: the deliveries it was sent would lose where they went.
CREATE OR REPLACE TRIGGER webhook_endpoints_never_deleted BEFORE DELETE ON public.webhook_endpoints FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('webhook endpoints cannot be deleted; disable them instead');

-- Without it: an older reserve could replace a newer one and let a payout spend the reserve.
CREATE OR REPLACE TRIGGER xrpl_account_reserves_move_forward
    BEFORE UPDATE ON public.xrpl_account_reserves
    FOR EACH ROW WHEN (NEW.observed_ledger < OLD.observed_ledger)
    EXECUTE FUNCTION public.reject_mutation('an XRPL account reserve observation never moves backwards');

CREATE OR REPLACE TRIGGER xrpl_account_reserves_never_deleted BEFORE DELETE ON public.xrpl_account_reserves FOR EACH ROW EXECUTE FUNCTION public.reject_mutation('XRPL account reserve observations are not deleted');
