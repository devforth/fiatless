-- Migration 95 — Solana's signed consolidation evidence.
--
-- Migration 86 taught the shared sweep schema a Solana IDENTITY: base58
-- addresses in every shape CHECK, 128-character transaction hashes, a flat
-- lamport fee mode, a native plan whose fee is not taken out of the balance it
-- moves, a ten-byte SPL instruction, the address lane mutex, and the signed
-- intent's own protocol vocabulary. What it did not add is the one row a signed
-- Solana consolidation needs and no other family's table can hold: the TYPED
-- record of its replay fence.
--
-- # Why a typed sidecar and not the intent's JSONB
--
-- evm_sweep_signed_transaction_intents.protocol_identity already carries
-- recent_blockhash and last_valid_block_height — migration 86's trigger refuses
-- an intent without them. That is enough to VALIDATE a write and not enough to
-- QUERY one: the no-send proof has to compare a blockhash horizon against a
-- block height the cluster reported, and a predicate over
-- `protocol_identity ->> 'last_valid_block_height'` compares TEXT, where '9'
-- sorts after '10'. Migration 36 made exactly this argument for Tron's
-- expiration, and the reasoning transfers unchanged.
--
-- # Why the horizon is a BLOCK HEIGHT and nothing else
--
-- Solana counts two things and they are not convertible. Slots are allocated
-- every ~400ms whether or not their leader produces, so a skipped slot advances
-- the SLOT number and not the BLOCK HEIGHT; the gap between the counters grows
-- with every skip and never closes. Canonical ingestion tracks its progress in
-- slots — chain_blocks.position is a slot — while a blockhash expiry is stated
-- in block height. So this column cannot be compared against chain_blocks, and
-- it cannot be compared against clock_timestamp() either. It is comparable only
-- against a height read from the cluster.
--
-- That is why this migration adds the ROW and not the exit. The
-- expired_unsent proof lives in protect_evm_sweep_leg_execution, which reads
-- tron_sweep_transaction_intents by name; teaching it this family's proof needs
-- a durable record of an observed cluster height as well, and that is separate
-- work with its own review. Until it lands a Solana consolidation that never
-- lands keeps its fee hold — which is why the lane refuses to compose on
-- mainnet (internal/app/chains/solana.go). Writing this row NOW is what makes
-- that later work a trigger change rather than a data migration over signed
-- evidence.

BEGIN;
SET LOCAL search_path = public, pg_catalog;

DO $$
BEGIN
    IF current_user <> 'fiatless_schema_owner' THEN
        RAISE EXCEPTION 'migration 95 must run as fiatless_schema_owner, got %', current_user
            USING ERRCODE = '42501';
    END IF;
END;
$$;

-- Sessions FIRST, matching migrations 27, 28, 30, 33, 34, 36 and 86. A live
-- queue writer holds chain policy in RowShare and then reaches into the
-- execution tables through its insert trigger, so a schema change that grabs an
-- execution table before evm_sweep_sessions closes that cycle and is killed as a
-- deadlock rather than waiting cleanly.
LOCK TABLE public.evm_sweep_sessions IN ACCESS EXCLUSIVE MODE;
LOCK TABLE public.evm_sweep_signed_transaction_intents IN ACCESS EXCLUSIVE MODE;

-- Shaped after tron_sweep_transaction_intents from migration 36, which does the
-- same job for that family. They stay separate tables rather than one shared one
-- for the reason migration 36 gave about its own split from the withdrawal
-- lane's table: the columns are not the same facts. Tron pins a reference block
-- and a wall-clock expiration; Solana pins a blockhash and a BLOCK HEIGHT. A
-- shared table would have to make both sets nullable, and a nullable proof
-- column is a proof that can be absent.
CREATE TABLE public.solana_sweep_transaction_intents (
    signed_transaction_intent_id UUID PRIMARY KEY,
    evm_sweep_leg_execution_id UUID NOT NULL,
    blockchain_id UUID NOT NULL REFERENCES public.blockchains(id) ON DELETE RESTRICT,

    -- The recent blockhash the signed bytes commit to. It is base58 and CASE
    -- SIGNIFICANT, so it is stored and compared exactly.
    --
    -- The band is 32..44 and not the 35..44 the ADDRESS checks use. That is not
    -- an inconsistency: the address floor of 35 exists to keep Solana's shape
    -- from overlapping Tron's exactly-34, and to refuse the '1'-padded system
    -- constants. Neither concern applies to a blockhash column, which no address
    -- predicate ever reads, and a 32-byte hash genuinely can encode to 32
    -- characters.
    recent_blockhash TEXT NOT NULL CHECK (
        recent_blockhash ~ '^[1-9A-HJ-NP-Za-km-z]{32,44}$'
    ),
    -- The last block height at which that blockhash is still accepted. This is
    -- the column the no-send proof exists for, and it is what makes a
    -- non-inclusion PROVABLE rather than merely unobserved.
    last_valid_block_height BIGINT NOT NULL CHECK (last_valid_block_height > 0),

    -- The FEE PAYER, which on a consolidation is the treasury. It is recorded
    -- because a Solana transaction names no sender: canonical ingestion writes
    -- message account zero as sender_address, so this is the value settlement
    -- compares against — see sweepSettlementSenderMatches, which branches on the
    -- profile's FeePayerIsSeparate for exactly this reason.
    --
    -- Same shape and same exclusions as every other Solana address column
    -- migration 86 wrote, so a burn address or a system constant cannot be
    -- recorded as having paid for anything.
    fee_payer_address TEXT NOT NULL CHECK (
        fee_payer_address ~ '^[1-9A-HJ-NP-Za-km-z]{35,44}$' AND
        fee_payer_address <> '11111111111111111111111111111111' AND
        fee_payer_address <> '1nc1nerator11111111111111111111111111111111'
    ),

    -- The transaction hash, denormalized from the intent so a proof reads one
    -- row, and CHECKed against the intent by the trigger below.
    --
    -- 128 hex characters, not 64: a Solana transaction is identified by its
    -- FIRST SIGNATURE, which is 64 bytes. Migration 86 widened exactly three
    -- tx_hash CHECKs to admit that form and deliberately left every BLOCK hash
    -- at 64. The 0x prefix is this deployment's ONE spelling — the Solana
    -- decoder normalises every identifier to 0x-hex before it reaches
    -- chain_transactions — and a bare-hex alternative here would be a second
    -- spelling of one identity, which is how a settlement fails to find its own
    -- transaction.
    transaction_hash TEXT NOT NULL CHECK (
        transaction_hash ~ '^0x[0-9a-f]{128}$' AND
        transaction_hash <> '0x' || repeat('0', 128)
    ),

    -- The ceiling this leg was reserved against, in lamports. It covers the base
    -- fee for BOTH signatures plus, on an SPL consolidation, the rent-exempt
    -- minimum for the treasury's associated token account when that account does
    -- not yet exist.
    --
    -- Recorded here rather than only on the plan because rent is a third
    -- reservation purpose beside principal and fee, and an operator reading a
    -- signed consolidation should be able to see what was held for it without
    -- re-deriving which plan the leg belonged to.
    maximum_fee_lamports BIGINT NOT NULL CHECK (maximum_fee_lamports > 0),

    created_at TIMESTAMPTZ(6) NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CONSTRAINT uq_solana_sweep_transaction_intents_identity
        UNIQUE (signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id),
    CONSTRAINT fk_solana_sweep_transaction_intents_intent
        FOREIGN KEY (
            signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id
        )
        REFERENCES public.evm_sweep_signed_transaction_intents(
            id, evm_sweep_leg_execution_id, blockchain_id
        )
        ON DELETE RESTRICT
);

-- The index the no-send proof will scan. It is created now, with the table,
-- because adding it later would need an ACCESS EXCLUSIVE lock on a table that by
-- then holds signed money evidence.
CREATE INDEX idx_solana_sweep_transaction_intents_horizon
    ON public.solana_sweep_transaction_intents (blockchain_id, last_valid_block_height);

-- The sidecar's hash must be the intent's hash, and the intent must be a Solana
-- one. Without the first, a proof would look for the wrong transaction on the
-- cluster and find nothing — which is indistinguishable from a genuine
-- non-inclusion. Without the second, a Tron or EVM intent could acquire a
-- blockhash horizon it never signed.
CREATE FUNCTION public.validate_new_solana_sweep_transaction_intent()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
DECLARE
    intent_hash TEXT;
    intent_protocol TEXT;
    intent_blockhash TEXT;
    intent_horizon TEXT;
BEGIN
    SELECT intent.tx_hash, intent.protocol,
           intent.protocol_identity ->> 'recent_blockhash',
           intent.protocol_identity ->> 'last_valid_block_height'
      INTO intent_hash, intent_protocol, intent_blockhash, intent_horizon
      FROM public.evm_sweep_signed_transaction_intents AS intent
     WHERE intent.id = NEW.signed_transaction_intent_id
     FOR SHARE;
    IF NOT FOUND THEN
        RAISE EXCEPTION 'a Solana sweep intent record requires its signed intent'
            USING ERRCODE = '23503';
    END IF;
    IF intent_protocol <> 'solana' THEN
        RAISE EXCEPTION 'a Solana sweep intent record cannot describe a % intent',
            intent_protocol
            USING ERRCODE = '23514';
    END IF;
    IF intent_hash IS DISTINCT FROM NEW.transaction_hash THEN
        RAISE EXCEPTION 'a Solana sweep intent record must carry its signed intent hash'
            USING ERRCODE = '23514';
    END IF;
    -- The two copies of the replay fence must agree. They are written by one
    -- statement pair from one signed transaction, so a disagreement means a bug
    -- rather than a race — and the consequence of letting it through is that the
    -- no-send proof fires against a window the signed bytes do not have.
    IF intent_blockhash IS DISTINCT FROM NEW.recent_blockhash THEN
        RAISE EXCEPTION 'a Solana sweep intent record must carry its signed blockhash'
            USING ERRCODE = '23514';
    END IF;
    IF intent_horizon IS DISTINCT FROM NEW.last_valid_block_height::text THEN
        RAISE EXCEPTION 'a Solana sweep intent record must carry its signed blockhash horizon'
            USING ERRCODE = '23514';
    END IF;
    RETURN NEW;
END;
$$;

CREATE TRIGGER solana_sweep_transaction_intents_validate
BEFORE INSERT ON public.solana_sweep_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.validate_new_solana_sweep_transaction_intent();

CREATE FUNCTION public.reject_solana_sweep_transaction_intent_mutation()
RETURNS trigger
LANGUAGE plpgsql
SECURITY INVOKER
SET search_path = pg_catalog, public
AS $$
BEGIN
    RAISE EXCEPTION 'Solana sweep transaction intents are immutable'
        USING ERRCODE = '55000';
END;
$$;

CREATE TRIGGER solana_sweep_transaction_intents_immutable
BEFORE UPDATE OR DELETE ON public.solana_sweep_transaction_intents
FOR EACH ROW
EXECUTE FUNCTION public.reject_solana_sweep_transaction_intent_mutation();

-- The INSERT grant names every column the writer supplies. created_at is
-- included because a role with no grant on a defaulted column cannot insert the
-- row at all on some PostgreSQL paths, which is a failure that names a
-- permission rather than a column and cost this project a debugging session
-- once already.
GRANT SELECT ON public.solana_sweep_transaction_intents TO fiatless_runtime;
GRANT SELECT ON public.solana_sweep_transaction_intents TO fiatless_sweep_writer;
GRANT INSERT (
    signed_transaction_intent_id, evm_sweep_leg_execution_id, blockchain_id,
    recent_blockhash, last_valid_block_height, fee_payer_address,
    transaction_hash, maximum_fee_lamports, created_at
) ON public.solana_sweep_transaction_intents TO fiatless_sweep_writer;

COMMIT;
