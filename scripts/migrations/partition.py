#!/usr/bin/env python3
"""G0 steps 4-6: partition the audited final schema into eight migration versions.

Reads the pg_dump artefact produced by scripts/migrations/build-schema.sh and emits
16 files. It is a partition, not a rewrite: every object block is routed to exactly
one version and the script FAILS if any block is dropped, duplicated, or lands in no
version. That guard is the point -- a squash that silently loses an object would
pass every later test that does not happen to touch it.

Tables go to versions 1-7 by responsibility, with their indexes. Everything that
can depend on any table -- constraints, functions, triggers, views, grants, comments
-- goes to version 8, which makes the up order dependency-safe without any
per-object sorting and makes the down order simply the reverse.
"""
import re
import sys
from collections import OrderedDict
from pathlib import Path

# ---------------------------------------------------------------- classification
# The plan's responsibility table. Legacy pre-canonical tables (transactions,
# tokens, sweeps, utxos, sweeping_sessions) are placed with the responsibility they
# serve rather than in a "legacy" slot the plan does not have; all five are still
# referenced, so none is dropped here.
TABLE_VERSION = {
    # 1 — networks/assets, projects, wallets, address identity
    "coins": 1, "chains": 1, "blockchains": 1, "tokens": 1,
    "chain_assets": 1, "chain_asset_states": 1, "asset_allowlist_revisions": 1,
    "confirmation_policies": 1, "confirmation_policy_heads": 1,
    "chain_runtime_identities": 1, "chain_signer_bindings": 1,
    "projects": 1, "wallets": 1, "wallet_meta": 1,
    "deposit_wallets": 1, "deposit_wallet_requested_assets": 1,

    # 2 — canonical chain data, checkpoints, history activation, discovery
    "chain_blocks": 2, "chain_transactions": 2, "chain_events": 2,
    "chain_event_observations": 2, "chain_effects": 2,
    "chain_ingest_conflicts": 2, "chain_sync_checkpoints": 2,
    "history_backfill_jobs": 2, "history_backfill_job_assets": 2,
    "wallet_sync_cursors": 2, "blockchain_parses": 2,
    "project_chain_transactions": 2, "project_chain_transaction_roles": 2,
    "transactions": 2,

    # 3 — ledger/accounting, confirmations, canonical reorg roots, outbox
    "project_asset_accounts": 3, "project_asset_postings": 3,
    "outbound_canonical_reorg_cases": 3,
    "outbound_canonical_reorg_account_fences": 3,
    "outbound_canonical_reorg_posting_links": 3,
    "outbox_events": 3,

    # 4 — withdrawals, signing generations, reservations, family outbound state
    "withdrawals": 4, "withdrawal_reservations": 4,
    "signed_transaction_intents": 4, "outbound_broadcast_attempts": 4,
    "outbound_reconciliation_cases": 4,
    "evm_nonce_allocations": 4, "evm_account_nonce_states": 4,
    "bitcoin_transaction_intents": 4, "tron_transaction_intents": 4,
    "solana_transaction_intents": 4, "xrpl_transaction_intents": 4,
    "xrpl_account_reserves": 4, "xrpl_trust_lines": 4,
    "xrpl_supported_issuers": 4,

    # 5 — internal consolidation, fee/rent/reserve holds, Bitcoin UTXOs
    "evm_sweep_sessions": 5, "evm_sweep_items": 5,
    "evm_sweep_native_plans": 5, "evm_sweep_erc20_plans": 5,
    "evm_sweep_erc20_plan_legs": 5, "evm_sweep_leg_executions": 5,
    "evm_sweep_balance_observations": 5,
    "evm_sweep_erc20_balance_observations": 5,
    "evm_sweep_fee_reservations": 5, "evm_sweep_fee_settlements": 5,
    "evm_sweep_nonce_allocations": 5,
    "evm_sweep_signed_transaction_intents": 5,
    "evm_sweep_broadcast_attempts": 5, "evm_sweep_transaction_links": 5,
    "evm_sweep_reconciliation_cases": 5,
    "evm_sweep_canonical_reorg_cases": 5,
    "evm_sweep_canonical_reorg_account_fences": 5,
    "bitcoin_sweep_runs": 5, "bitcoin_sweep_intents": 5,
    "bitcoin_sweep_broadcast_attempts": 5,
    "bitcoin_sweep_transaction_links": 5,
    "bitcoin_utxos": 5, "bitcoin_utxo_reservations": 5,
    "bitcoin_utxo_ingestion_cursors": 5,
    "solana_sweep_transaction_intents": 5,
    "tron_sweep_transaction_intents": 5,
    "xrpl_sweep_transaction_intents": 5, "xrpl_sweep_account_reserves": 5,
    "sweeping_sessions": 5, "sweeps": 5, "utxos": 5,

    # 6 — external API authority, idempotency, rate limits, webhooks
    "api_keys": 6, "api_rate_limit_counters": 6, "idempotency_keys": 6,
    "webhook_endpoints": 6, "webhook_deliveries": 6,

    # 7 — operator reconciliation, audit, task health, security state
    "audit_events": 7, "task_health": 7, "admin_users": 7,
}

# The one obsolete object: no model, no caller, no reference outside the migrations
# that create it. See docs/G0-BASELINE-EQUIVALENCE.md.
DROP_TABLES = {"blockchain_parse_errors"}

# golang-migrate owns this table; it must not appear in the baseline.
MIGRATE_OWNED = {"schema_migrations"}

# The whole seed set of the audited stream: ONE row, the deterministic default
# project migration 6 inserted. Everything else in the database is created at
# runtime. `pg_dump --schema-only` excludes data, so the first compact stream had
# schema equality and no seed row -- and 708 tests failed on *_project_id_fkey and
# "record not found". That is why the plan says schema equality without behavioural
# equality is insufficient, demonstrated.
#
# The statement is the INTENT, not the dumped literal: created_at/updated_at and
# rate_limit_per_minute come from column defaults, so a fresh install stamps its own
# clock rather than replaying the clock of the build this baseline was derived from.
#
# The provenance marker names THIS version rather than migration 6. Nothing in the
# application reads it -- only the migration's own down, to delete just its own row
# -- so a marker naming a migration that no longer exists would make that guarantee
# unmatchable. This is a declared data difference from the audited stream.
SEED_UP = """-- V1 is deliberately single-tenant. The deterministic project makes bootstrap
-- API keys project-scoped without hiding an implicit tenant in application code.
-- The metadata marker lets the rollback remove only a row this migration created,
-- and only while it remains unreferenced.
INSERT INTO projects (id, slug, name, status, metadata)
VALUES (
    '00000000-0000-0000-0000-000000000001',
    'default',
    'Default project',
    'active',
    '{"provisioned_by":"migration:8_functions_triggers_views_constraints_grants"}'::jsonb
)
ON CONFLICT (id) DO NOTHING;
"""

SEED_DOWN = """-- Remove only the row this migration created, and only while nothing references
-- it. A rollback that deleted a project an operator had started using would be
-- destroying data to undo a schema change.
DELETE FROM projects
 WHERE id = '00000000-0000-0000-0000-000000000001'
   AND metadata->>'provisioned_by' =
       'migration:8_functions_triggers_views_constraints_grants'
   AND NOT EXISTS (SELECT 1 FROM deposit_wallets WHERE project_id = projects.id)
   AND NOT EXISTS (SELECT 1 FROM api_keys WHERE project_id = projects.id);
"""

RESPONSIBILITY = {
    1: "networks_assets_projects_wallets",
    2: "canonical_chain_history_discovery",
    3: "ledger_confirmations_reorg_outbox",
    4: "withdrawals_signing_outbound_state",
    5: "consolidation_holds_bitcoin_utxos",
    6: "external_api_idempotency_webhooks",
    7: "operator_audit_task_health_security",
    8: "functions_triggers_views_constraints_grants",
}


def parse_blocks(dump: str):
    """Split the dump into (name, type, body) using pg_dump's own object headers."""
    header = re.compile(
        r"^--\n-- Name: (?P<name>.*?); Type: (?P<type>[A-Z ]+); Schema: .*?; Owner: .*?\n--\n",
        re.M,
    )
    matches = list(header.finditer(dump))
    if not matches:
        sys.exit("no pg_dump object headers found; is this a --schema-only dump?")
    preamble = dump[: matches[0].start()]
    blocks = []
    for index, match in enumerate(matches):
        end = matches[index + 1].start() if index + 1 < len(matches) else len(dump)
        blocks.append(
            {
                "name": match.group("name"),
                "type": match.group("type").strip(),
                # psql meta-commands (\restrict, \unrestrict) are stripped:
                # golang-migrate sends raw SQL to the server, which rejects a
                # backslash command with a bare syntax error naming only "\".
                "body": strip_psql(dump[match.end(): end]),
                "header": match.group(0),
            }
        )
    return preamble, blocks


def strip_psql(body: str) -> str:
    r"""Remove psql-only meta-commands from an object body.

    pg_dump 18 emits \restrict/\unrestrict around its output as a psql-injection
    guard. They are meaningless to golang-migrate, which sends statements straight
    to the server, and produce `syntax error at or near "\"` -- an error naming
    neither the file nor the object.

    The r-prefix is load-bearing: \u in a normal docstring starts a unicode escape,
    so spelling \unrestrict here without it is a SyntaxError in this file.
    """
    return "\n".join(
        line for line in body.split("\n") if not line.startswith("\\")
    )


# pg_dump names an ACL or COMMENT block after the object KIND first
# ("TABLE blockchain_parse_errors", "FUNCTION foo(uuid)"), while it names a
# CONSTRAINT or TRIGGER block after the TABLE first ("mytable mytable_pkey"). Reading
# field 1 for both routes every ACL to a table literally called "TABLE" -- which is
# how the first attempt at this emitted a GRANT on a table it had just dropped, and
# the failure arrived from PostgreSQL rather than from the accounting guard below.
OBJECT_KINDS = {
    "TABLE", "VIEW", "FUNCTION", "SEQUENCE", "SCHEMA", "COLUMN", "TYPE",
    "MATERIALIZED", "INDEX", "CONSTRAINT", "TRIGGER",
}


def table_of(block) -> str:
    """The table a block belongs to, for routing indexes and per-table objects."""
    name = block["name"]
    if block["type"] == "TABLE":
        return name
    fields = name.split()
    if not fields:
        return name
    if fields[0] in OBJECT_KINDS:
        # kind-first: the object is field 2, minus any argument list.
        if len(fields) < 2:
            return name
        return fields[1].split("(")[0]
    # table-first: CONSTRAINT / FK CONSTRAINT / TRIGGER.
    return fields[0]


def main() -> None:
    dump_path, out_dir = Path(sys.argv[1]), Path(sys.argv[2])
    out_dir.mkdir(parents=True, exist_ok=True)
    preamble, blocks = parse_blocks(dump_path.read_text())

    tables = [b["name"] for b in blocks if b["type"] == "TABLE"]
    known = set(TABLE_VERSION) | DROP_TABLES | MIGRATE_OWNED
    unclassified = [t for t in tables if t not in known]
    if unclassified:
        sys.exit(f"unclassified tables (refusing to guess): {unclassified}")
    missing = [t for t in TABLE_VERSION if t not in tables]
    if missing:
        sys.exit(f"classified tables that do not exist in the dump: {missing}")

    versions = OrderedDict((n, []) for n in range(1, 9))
    dropped, routed = [], 0
    for block in blocks:
        kind, name = block["type"], block["name"]
        if kind == "SCHEMA":
            continue  # golang-migrate connects to an existing schema
        owner = table_of(block)
        if owner in DROP_TABLES or owner in MIGRATE_OWNED:
            dropped.append(f"{kind}:{name}")
            continue
        if kind == "TABLE":
            versions[TABLE_VERSION[name]].append(block)
        elif kind == "INDEX":
            # An index's own name does not name its table, so read it from the body.
            match = re.search(r"\bON public\.(\w+)", block["body"])
            if not match:
                sys.exit(f"cannot find the table for index {name}")
            target = match.group(1)
            if target in DROP_TABLES or target in MIGRATE_OWNED:
                dropped.append(f"{kind}:{name}")
                continue
            versions[TABLE_VERSION[target]].append(block)
        else:
            versions[8].append(block)
        routed += 1

    if routed + len(dropped) + 1 != len(blocks):  # +1 for SCHEMA
        sys.exit(
            f"block accounting failed: routed {routed} + dropped {len(dropped)} + 1 "
            f"!= {len(blocks)}"
        )

    for number, items in versions.items():
        name = f"{number}_{RESPONSIBILITY[number]}"
        up = out_dir / f"{name}.up.sql"
        lines = [
            "BEGIN;",
            "SET LOCAL search_path = pg_catalog, public;",
            "",
            "DO $guard$",
            "BEGIN",
            "    IF current_user <> 'fiatless_schema_owner' THEN",
            f"        RAISE EXCEPTION 'migration {number} must run as "
            "fiatless_schema_owner, got %', current_user",
            "            USING ERRCODE = '42501';",
            "    END IF;",
            "END;",
            "$guard$;",
            "",
            f"-- v1 baseline version {number} — {RESPONSIBILITY[number].replace('_', ' ')}.",
            "--",
            "-- Part of the compact baseline that replaced versions 1-112. The audited",
            "-- pre-squash stream is tag legacy-migration-baseline-v0; this file is the",
            "-- END STATE of the objects it owns, not a replay of how they got there.",
            "",
        ]
        for block in items:
            lines.append(block["header"].rstrip("\n"))
            lines.append(block["body"].rstrip("\n"))
            lines.append("")
        if number == 8:
            lines += [SEED_UP, ""]
        lines += ["COMMIT;", ""]
        up.write_text("\n".join(lines))

        # ---- down: exactly what this version created, reverse dependency order --
        down = out_dir / f"{name}.down.sql"
        drop = [
            "BEGIN;",
            "SET LOCAL search_path = pg_catalog, public;",
            "",
            "DO $guard$",
            "BEGIN",
            "    IF current_user <> 'fiatless_schema_owner' THEN",
            f"        RAISE EXCEPTION 'migration {number} rollback must run as "
            "fiatless_schema_owner, got %', current_user",
            "            USING ERRCODE = '42501';",
            "    END IF;",
            "END;",
            "$guard$;",
            "",
            f"-- Rollback of baseline version {number}.",
            "",
        ]
        # Reverse the creation order within the version, and drop by kind so a
        # trigger never outlives the function it calls and a constraint never
        # outlives the table it sits on.
        # Foreign keys must go before the primary/unique constraints they
        # reference, or PostgreSQL refuses with "cannot drop constraint X because
        # other objects depend on it" -- which is what the first version of this
        # down did, at v8, after emitting 140 successful DROP FUNCTIONs.
        triggers, views, fks, constraints, functions, tables = [], [], [], [], [], []
        for block in items:
            kind, obj = block["type"], block["name"]
            if kind == "TRIGGER":
                target, trigger = obj.split()[0], obj.split()[1]
                triggers.append(
                    f"DROP TRIGGER IF EXISTS {trigger} ON public.{target};")
            elif kind == "VIEW":
                views.append(f"DROP VIEW IF EXISTS public.{obj} CASCADE;")
            elif kind in ("CONSTRAINT", "FK CONSTRAINT", "CHECK CONSTRAINT"):
                target, constraint = obj.split()[0], obj.split()[1]
                statement = (f"ALTER TABLE IF EXISTS public.{target} "
                             f"DROP CONSTRAINT IF EXISTS {constraint};")
                (fks if kind == "FK CONSTRAINT" else constraints).append(statement)
            elif kind == "FUNCTION":
                functions.append(f"DROP FUNCTION IF EXISTS public.{obj};")
            elif kind == "TABLE":
                tables.append(f"DROP TABLE IF EXISTS public.{obj} CASCADE;")
            # INDEX and ACL need no statement: an index dies with its table, and a
            # grant dies with the object it was made on.
        for group in (triggers, views, fks, constraints, functions,
                      list(reversed(tables))):
            drop.extend(group)
            if group:
                drop.append("")
        if number == 8:
            drop += [SEED_DOWN, ""]
        drop += ["COMMIT;", ""]
        down.write_text("\n".join(drop))

    print(f"routed {routed} blocks, dropped {len(dropped)}")
    for number, items in versions.items():
        kinds = {}
        for block in items:
            kinds[block["type"]] = kinds.get(block["type"], 0) + 1
        print(f"  v{number}: {len(items):4d} blocks  {kinds}")
    print("dropped:", ", ".join(dropped) if dropped else "(none)")


if __name__ == "__main__":
    main()
