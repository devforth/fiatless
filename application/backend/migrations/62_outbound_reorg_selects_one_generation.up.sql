BEGIN;
SET LOCAL search_path = pg_catalog, public;

DO $migration$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 62 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$migration$;

-- Migration 62 — an orphaned withdrawal is fenced by ONE generation, and rent
-- is one of the things it may have paid for.
--
-- # What migration 14 assumed
--
-- Migration 14 wrote its guards against a withdrawal that is signed once and
-- costs exactly two things. Both halves of that are false off EVM.
--
-- A withdrawal is signed once per ATTEMPT. Tron, Solana and XRPL all re-sign
-- rather than rebroadcast — a new blockhash, a new reference block, the same
-- sequence — and every lane writes a fresh set of holds at the new attempt
-- number while leaving the previous set in place, released, forever. So a
-- second-attempt payment has four withdrawal_reservations rows, not two. This
-- migration's case_fences guard demanded a fence for EVERY reservation of the
-- withdrawal, which meant a case had to fence two accounts it never spent from
-- and whose holds were already released. It could not, so the deferred check
-- fired at COMMIT, inside the canonical scanner's rewind transaction, and the
-- whole rewind rolled back. The chain then could not rewind past that block at
-- all: not the withdrawal, not the deposits in the same block, nothing.
--
-- The fix is to read one generation — the one belonging to the signed intent
-- this case names. That intent's signing_generation is written by the same
-- statement that writes its holds' generation, on every chain, so it is the
-- exact key for "the holds that paid for THIS transaction".
--
-- # And the third cost
--
-- Migration 59 gave an SPL payment a third hold and a third settlement posting:
-- the rent that funds a destination token account which did not exist. The
-- fence table admitted only ('principal','network_fee'), so a case could not
-- fence that hold, the case_fences guard then found an unfenced reservation, and
-- a perfectly ordinary FIRST-attempt SPL withdrawal was equally unrewindable.
--
-- Rent is admitted here as optional rather than required: the same lane pays no
-- rent when the destination already holds the mint, and both shapes are correct.
--
-- Note the two vocabularies, which are NOT unified: a reservation's purpose is
-- 'account_rent' and its settlement posting's role is 'rent'. Migration 59 chose
-- those independently and both are load-bearing in their own CHECKs. The posting
-- link guard below maps between them explicitly rather than pretending they are
-- the same string.
--
-- # Counts are read, never assumed
--
-- The resolution guard required exactly two orphan reversals for a confirmed
-- withdrawal. A rent-bearing one has three. Rather than change 2 to 3 — which
-- would break the native case the same way — the expected number is now COUNTED
-- from the immutable settlement roots the withdrawal actually has. There is
-- exactly one such set per withdrawal: a withdrawal settles once, and
-- project_asset_postings is append-only.

-- ── The rent fence ─────────────────────────────────────────────────────────

ALTER TABLE public.outbound_canonical_reorg_account_fences
    DROP CONSTRAINT IF EXISTS outbound_canonical_reorg_account_fences_purpose_check;
ALTER TABLE public.outbound_canonical_reorg_account_fences
    ADD CONSTRAINT outbound_canonical_reorg_account_fences_purpose_check CHECK (
        purpose IN ('principal', 'network_fee', 'account_rent')
    );

-- ── A fence owns a hold of its case's own generation ────────────────────────

CREATE OR REPLACE FUNCTION public.validate_new_outbound_canonical_reorg_account_fence()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    case_status VARCHAR(32);
    case_withdrawal UUID;
    case_generation BIGINT;
    account_status VARCHAR(16);
    account_reason VARCHAR(100);
BEGIN
    SELECT reorg.status, reorg.withdrawal_id, intent.signing_generation
      INTO case_status, case_withdrawal, case_generation
      FROM outbound_canonical_reorg_cases reorg
      JOIN signed_transaction_intents intent
        ON intent.id = reorg.signed_transaction_intent_id
     WHERE reorg.id = NEW.case_id
       AND reorg.project_id = NEW.project_id
       AND reorg.blockchain_id = NEW.blockchain_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'account fence requires an unresolved canonical reorg case'
            USING ERRCODE = '23514';
    END IF;

    SELECT account.status, account.status_reason_code
      INTO account_status, account_reason
      FROM project_asset_accounts account
     WHERE account.id = NEW.project_asset_account_id
       AND account.project_id = NEW.project_id
       AND account.blockchain_id = NEW.blockchain_id
       AND account.chain_asset_id = NEW.chain_asset_id
     FOR UPDATE;
    IF NOT FOUND OR account_status <> 'frozen' OR
       account_reason IS DISTINCT FROM 'outbound_canonical_reorg' THEN
        RAISE EXCEPTION 'canonical reorg account fence requires its matching fail-closed frozen account'
            USING ERRCODE = '23514';
    END IF;

    -- The generation is the whole point. An earlier attempt's hold sits on the
    -- same account with the same purpose and was RELEASED without ever paying
    -- for this transaction; fencing against it would say this case owns money it
    -- never spent.
    IF NOT EXISTS (
        SELECT 1
          FROM withdrawal_reservations reservation
         WHERE reservation.withdrawal_id = case_withdrawal
           AND reservation.generation = case_generation
           AND reservation.project_asset_account_id = NEW.project_asset_account_id
           AND reservation.project_id = NEW.project_id
           AND reservation.blockchain_id = NEW.blockchain_id
           AND reservation.chain_asset_id = NEW.chain_asset_id
           AND reservation.purpose = NEW.purpose
    ) THEN
        RAISE EXCEPTION 'canonical reorg account fence must own a withdrawal reservation'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- ── A case fences every hold of its own generation, and no other ────────────

CREATE OR REPLACE FUNCTION public.validate_outbound_canonical_reorg_case_fences()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    current_status VARCHAR(32);
    case_generation BIGINT;
BEGIN
    SELECT status INTO current_status
      FROM outbound_canonical_reorg_cases
     WHERE id = NEW.id;
    IF NOT FOUND THEN
        RETURN NULL;
    END IF;

    SELECT intent.signing_generation INTO case_generation
      FROM signed_transaction_intents intent
     WHERE intent.id = NEW.signed_transaction_intent_id;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'canonical reorg case lost the signed intent it names'
            USING ERRCODE = '55000';
    END IF;

    IF current_status <> 'resolved' THEN
        IF NOT EXISTS (
            SELECT 1
              FROM outbound_canonical_reorg_account_fences fence
             WHERE fence.case_id = NEW.id
        ) OR EXISTS (
            SELECT 1
              FROM withdrawal_reservations reservation
             WHERE reservation.withdrawal_id = NEW.withdrawal_id
               AND reservation.generation = case_generation
               AND NOT EXISTS (
                   SELECT 1
                     FROM outbound_canonical_reorg_account_fences fence
                    WHERE fence.case_id = NEW.id
                      AND fence.project_asset_account_id = reservation.project_asset_account_id
                      AND fence.purpose = reservation.purpose
               )
        ) THEN
            RAISE EXCEPTION 'unresolved canonical reorg case must fence every reservation account'
                USING ERRCODE = '55000';
        END IF;
    END IF;

    IF EXISTS (
        SELECT 1
          FROM outbound_canonical_reorg_account_fences fence
          JOIN project_asset_accounts account ON account.id = fence.project_asset_account_id
         WHERE fence.case_id = NEW.id
           AND (
               EXISTS (
                   SELECT 1
                     FROM outbound_canonical_reorg_cases owner
                     JOIN outbound_canonical_reorg_account_fences owner_fence
                       ON owner_fence.case_id = owner.id
                    WHERE owner_fence.project_asset_account_id = fence.project_asset_account_id
                      AND owner.status <> 'resolved'
               )
               AND (
                   account.status <> 'frozen' OR
                   account.status_reason_code IS DISTINCT FROM 'outbound_canonical_reorg'
               )
           )
    ) THEN
        RAISE EXCEPTION 'canonical reorg case account ownership and frozen state diverged'
            USING ERRCODE = '55000';
    END IF;
    RETURN NULL;
END;
$$;

-- ── Resolution compensates exactly what was settled ─────────────────────────

CREATE OR REPLACE FUNCTION public.protect_outbound_canonical_reorg_case()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    expected_compensations BIGINT;
BEGIN
    IF TG_OP = 'DELETE' THEN
        RAISE EXCEPTION 'outbound canonical reorg cases cannot be deleted'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.id IS DISTINCT FROM OLD.id OR
       NEW.withdrawal_id IS DISTINCT FROM OLD.withdrawal_id OR
       NEW.project_id IS DISTINCT FROM OLD.project_id OR
       NEW.blockchain_id IS DISTINCT FROM OLD.blockchain_id OR
       NEW.chain_asset_id IS DISTINCT FROM OLD.chain_asset_id OR
       NEW.chain_transaction_id IS DISTINCT FROM OLD.chain_transaction_id OR
       NEW.signed_transaction_intent_id IS DISTINCT FROM OLD.signed_transaction_intent_id OR
       NEW.evm_nonce_allocation_id IS DISTINCT FROM OLD.evm_nonce_allocation_id OR
       NEW.generation IS DISTINCT FROM OLD.generation OR
       NEW.tx_hash IS DISTINCT FROM OLD.tx_hash OR
       NEW.former_withdrawal_status IS DISTINCT FROM OLD.former_withdrawal_status OR
       NEW.former_transaction_state IS DISTINCT FROM OLD.former_transaction_state OR
       NEW.former_inclusion_block_id IS DISTINCT FROM OLD.former_inclusion_block_id OR
       NEW.former_inclusion_position IS DISTINCT FROM OLD.former_inclusion_position OR
       NEW.former_inclusion_block_hash IS DISTINCT FROM OLD.former_inclusion_block_hash OR
       NEW.reason_code IS DISTINCT FROM OLD.reason_code OR
       NEW.audit_event_id IS DISTINCT FROM OLD.audit_event_id OR
       NEW.detected_at IS DISTINCT FROM OLD.detected_at OR
       NEW.created_at IS DISTINCT FROM OLD.created_at THEN
        RAISE EXCEPTION 'outbound canonical reorg identity and evidence are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.status = 'resolved' AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'resolved outbound canonical reorg cases are immutable'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.status IS NOT DISTINCT FROM OLD.status AND NEW IS DISTINCT FROM OLD THEN
        RAISE EXCEPTION 'canonical reorg case updates require a lifecycle transition'
            USING ERRCODE = '23514';
    END IF;
    IF NEW.status IS DISTINCT FROM OLD.status AND NOT (
        (OLD.status = 'open' AND NEW.status IN ('reappeared', 'operator_attention')) OR
        (OLD.status = 'reappeared' AND NEW.status IN ('operator_attention', 'resolved'))
    ) THEN
        RAISE EXCEPTION 'invalid outbound canonical reorg status transition % -> %', OLD.status, NEW.status
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'open' AND NEW.status = 'reappeared' AND NOT EXISTS (
        SELECT 1
          FROM chain_transactions transaction
          JOIN chain_blocks block
            ON block.id = transaction.inclusion_block_id
           AND block.blockchain_id = transaction.blockchain_id
           AND block.block_hash = transaction.inclusion_block_hash
         WHERE transaction.id = NEW.chain_transaction_id
           AND transaction.blockchain_id = NEW.blockchain_id
           AND transaction.tx_hash = NEW.tx_hash
           AND transaction.state = 'confirmed'
           AND transaction.succeeded IS NOT NULL
           AND block.status = 'canonical'
           AND EXISTS (
               SELECT 1
                 FROM chain_events event
                WHERE event.chain_transaction_id = transaction.id
                  AND event.blockchain_id = transaction.blockchain_id
                  AND event.block_id = block.id
                  AND event.block_hash = block.block_hash
                  AND event.status = 'canonical'
           )
           AND (
               NEW.former_withdrawal_status IN ('broadcast', 'confirming') OR
               (NEW.former_withdrawal_status = 'confirmed' AND transaction.succeeded) OR
               (NEW.former_withdrawal_status = 'failed' AND NOT transaction.succeeded)
           )
    ) THEN
        RAISE EXCEPTION 'canonical reappearance requires the exact confirmed transaction and canonical inclusion'
            USING ERRCODE = '23514';
    END IF;
    IF OLD.status = 'reappeared' AND NEW.status = 'resolved' THEN
        -- Counted, not assumed. Two is what a native transfer settles; an SPL
        -- payment that opened a token account settles three, and a failed one
        -- settles only its fee. The roots are immutable and there is one set per
        -- withdrawal, so this is the exact number of debits to undo and redo.
        SELECT count(*) INTO expected_compensations
          FROM project_asset_postings root
         WHERE root.withdrawal_id = NEW.withdrawal_id
           AND root.source_type = 'withdrawal_settlement';
        IF (
            (
                SELECT count(*)
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'orphan_reversal'
            ) <> expected_compensations OR
            (
                SELECT count(*)
                  FROM outbound_canonical_reorg_posting_links link
                 WHERE link.case_id = NEW.id
                   AND link.role = 'reappearance_redebit'
            ) <> expected_compensations OR
            EXISTS (
                SELECT 1
                  FROM outbound_canonical_reorg_posting_links orphan_link
                 WHERE orphan_link.case_id = NEW.id
                   AND orphan_link.role = 'orphan_reversal'
                   AND NOT EXISTS (
                       SELECT 1
                         FROM outbound_canonical_reorg_posting_links redebit_link
                         JOIN project_asset_postings redebit
                           ON redebit.id = redebit_link.posting_id
                        WHERE redebit_link.case_id = NEW.id
                          AND redebit_link.role = 'reappearance_redebit'
                          AND redebit.reverses_posting_id = orphan_link.posting_id
                   )
            )
        ) THEN
            RAISE EXCEPTION 'canonical reorg resolution requires complete append-only compensation evidence'
                USING ERRCODE = '23514';
        END IF;
    END IF;
    IF OLD.reappeared_at IS NOT NULL AND NEW.reappeared_at IS DISTINCT FROM OLD.reappeared_at THEN
        RAISE EXCEPTION 'canonical reappearance evidence is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF OLD.operator_attention_at IS NOT NULL AND
       NEW.operator_attention_at IS DISTINCT FROM OLD.operator_attention_at THEN
        RAISE EXCEPTION 'canonical reorg operator-attention evidence is immutable once recorded'
            USING ERRCODE = '55000';
    END IF;
    IF NEW.updated_at < OLD.updated_at THEN
        RAISE EXCEPTION 'canonical reorg update time cannot move backwards'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

-- ── An orphan reversal may undo a rent debit ────────────────────────────────

CREATE OR REPLACE FUNCTION public.validate_new_outbound_canonical_reorg_posting_link()
RETURNS trigger
LANGUAGE plpgsql
AS $$
DECLARE
    case_status VARCHAR(32);
    case_withdrawal UUID;
    case_project UUID;
    case_blockchain UUID;
    posting_project UUID;
    posting_blockchain UUID;
    posting_account UUID;
    posting_direction VARCHAR(8);
    posting_role VARCHAR(32);
    posting_source VARCHAR(32);
    reversed_posting_id UUID;
    original_withdrawal UUID;
    original_account UUID;
    original_role VARCHAR(32);
BEGIN
    SELECT reorg.status, reorg.withdrawal_id, reorg.project_id, reorg.blockchain_id
      INTO case_status, case_withdrawal, case_project, case_blockchain
      FROM outbound_canonical_reorg_cases reorg
     WHERE reorg.id = NEW.case_id;
    IF NOT FOUND OR case_status = 'resolved' THEN
        RAISE EXCEPTION 'posting link requires an unresolved canonical reorg case'
            USING ERRCODE = '23514';
    END IF;

    SELECT posting.project_id, posting.blockchain_id, posting.project_asset_account_id,
           posting.direction, posting.role, posting.source_type, posting.reverses_posting_id
      INTO posting_project, posting_blockchain, posting_account,
           posting_direction, posting_role, posting_source, reversed_posting_id
      FROM project_asset_postings posting
     WHERE posting.id = NEW.posting_id;
    IF NOT FOUND OR posting_project IS DISTINCT FROM case_project OR
       posting_blockchain IS DISTINCT FROM case_blockchain OR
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
                   posting.project_asset_account_id, posting.project_id,
                   posting.blockchain_id, posting.role, posting.source_type
              FROM project_asset_postings posting
             WHERE posting.id = reversed_posting_id
            UNION ALL
            SELECT parent.id, parent.reverses_posting_id, parent.withdrawal_id,
                   parent.project_asset_account_id, parent.project_id,
                   parent.blockchain_id, parent.role, parent.source_type
              FROM project_asset_postings parent
              JOIN posting_chain child ON child.reverses_posting_id = parent.id
        )
        SELECT root.withdrawal_id, root.project_asset_account_id, root.role
          INTO original_withdrawal, original_account, original_role
          FROM posting_chain root
         WHERE root.reverses_posting_id IS NULL
           AND root.source_type = 'withdrawal_settlement'
           AND root.role IN ('principal', 'network_fee', 'rent')
           AND root.project_id = case_project
           AND root.blockchain_id = case_blockchain;
        -- 'rent' is the POSTING's word for what the reservation called
        -- 'account_rent'. Migration 59 chose both spellings independently and
        -- both are enforced by CHECKs of their own, so the fence lookup
        -- translates rather than assuming they agree.
        IF NOT FOUND OR original_withdrawal IS DISTINCT FROM case_withdrawal OR
           original_account IS DISTINCT FROM posting_account OR NOT EXISTS (
               SELECT 1
                 FROM outbound_canonical_reorg_account_fences fence
                WHERE fence.case_id = NEW.case_id
                  AND fence.project_asset_account_id = posting_account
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
              FROM outbound_canonical_reorg_posting_links orphan_link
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

COMMENT ON TABLE public.outbound_canonical_reorg_account_fences IS
    'Append-only ownership of frozen project asset accounts by unresolved canonical reorg cases, for the holds of the case''s own signing generation.';

COMMIT;
