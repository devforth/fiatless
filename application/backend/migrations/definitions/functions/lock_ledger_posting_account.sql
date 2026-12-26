-- Rule: a posting's account belongs to its network and asset, its amount is exact in the asset's decimals, postings
--   to one account are written one at a time, and each posting says whether it is the treasury's: a reversal as the
--   posting it reverses, a chain effect if it is at the network's bound treasury address, an operator's adjustment
--   as its writer says, any other always.
-- Mechanism: row lock on the ledger account, before the posting is inserted; then it stamps at_treasury. It runs with
--   JIT and sequential scans off (definitions/README.md, Planner settings).
-- Without it: two postings could each pass the balance check alone and together overdraw the account, or a
--   customer's deposit would count as the treasury's money.
CREATE OR REPLACE FUNCTION public.lock_ledger_posting_account() RETURNS trigger
    LANGUAGE plpgsql
    SET search_path TO 'pg_catalog', 'public'
    SET jit TO 'off'
    SET enable_seqscan TO 'off'
    AS $$
BEGIN
    PERFORM 1
      FROM public.ledger_accounts
     WHERE id = NEW.ledger_account_id
       AND blockchain_id = NEW.blockchain_id
       AND chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'posting account identity does not match network/asset'
            USING ERRCODE = '23503';
    END IF;
    PERFORM public.validate_outbound_exact_asset_amount(
        NEW.chain_asset_id, NEW.blockchain_id, NEW.amount
    );
    -- The binding is read without a lock: rebind_chain_signer_binding moves it only while the network has no posting.
    -- Only an operator's adjustment says its own side: the credit of a deposit gap is a customer's.
    IF NEW.at_treasury IS NULL OR NEW.source_type <> 'operator_adjustment' THEN
        NEW.at_treasury := CASE
            WHEN NEW.reverses_posting_id IS NOT NULL THEN
                (SELECT reversed.at_treasury FROM public.ledger_postings AS reversed
                  WHERE reversed.id = NEW.reverses_posting_id)
            -- EXISTS: a network with no binding or no runtime identity answers false, never null.
            WHEN NEW.source_type = 'chain_effect' THEN EXISTS (
                SELECT 1
                  FROM public.chain_effects AS effect
                  JOIN public.chain_signer_bindings AS bound ON bound.blockchain_id = effect.blockchain_id
                  JOIN public.chain_runtime_identities AS runtime ON runtime.blockchain_id = bound.blockchain_id
                 WHERE effect.id = NEW.chain_effect_id
                   AND effect.address = public.effect_address_spelling(runtime.namespace, bound.main_address))
            ELSE TRUE
        END;
    END IF;
    RETURN NEW;
END;
$$;

COMMENT ON FUNCTION public.lock_ledger_posting_account() IS
    'Rule: a posting''s account belongs to its network and asset, its amount is exact in the asset''s decimals, '
    'postings to one account are written one at a time, and each posting says whether it is the treasury''s: a '
    'reversal as the posting it reverses, a chain effect if it is at the network''s bound treasury address, an '
    'operator''s adjustment as its writer says, any other always. Mechanism: row lock on the ledger '
    'account, before the posting is inserted; then it stamps at_treasury. It runs with JIT and sequential scans off '
    '(definitions/README.md, Planner settings). Without it: two postings could each pass the balance check alone and '
    'together overdraw the account, or a customer''s deposit would count as the treasury''s money.';

REVOKE ALL ON FUNCTION public.lock_ledger_posting_account() FROM PUBLIC;
GRANT ALL ON FUNCTION public.lock_ledger_posting_account() TO fiatless_runtime;

-- Rule: a posting's account belongs to its network and asset, its amount is exact in the asset's decimals, postings
--   to one account are written one at a time, and each posting says whether it is the treasury's: a reversal as the
--   posting it reverses, a chain effect if it is at the network's bound treasury address, an operator's adjustment
--   as its writer says, any other always.
-- Mechanism: row lock: BEFORE INSERT row trigger running lock_ledger_posting_account.
-- Without it: two postings could each pass the balance check alone and together overdraw the account, or a
--   customer's deposit would count as the treasury's money.
CREATE OR REPLACE TRIGGER ledger_postings_lock_account BEFORE INSERT ON public.ledger_postings FOR EACH ROW EXECUTE FUNCTION public.lock_ledger_posting_account();
COMMENT ON TRIGGER ledger_postings_lock_account ON public.ledger_postings IS
    'Rule: a posting''s account belongs to its network and asset, its amount is exact in the asset''s decimals, '
    'postings to one account are written one at a time, and each posting says whether it is the treasury''s: a '
    'reversal as the posting it reverses, a chain effect if it is at the network''s bound treasury address, an '
    'operator''s adjustment as its writer says, any other always. Mechanism: row lock: BEFORE INSERT row '
    'trigger running lock_ledger_posting_account. Without it: two postings could each pass the balance check alone '
    'and together overdraw the account, or a customer''s deposit would count as the treasury''s money.';
