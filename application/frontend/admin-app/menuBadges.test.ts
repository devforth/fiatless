import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import { QUEUED_SQL } from "./api/overview.js";
import { CASE_KINDS } from "./custom/caseKinds.js";
import { BADGE_TOPICS, TABLE_TOPICS } from "./custom/liveTopics.js";
import {
  BADGE_TOOLTIPS,
  CASE_BADGE_SQL,
  FAILED_PAYOUTS_SQL,
  NETWORKS_BEHIND_SQL,
  NONCE_CASES_SQL,
  OPEN_ARRIVALS_SQL,
  OPEN_DEPOSIT_GAPS_SQL,
  OPEN_INCIDENTS_COUNT_SQL,
  casesBadge,
  networksBadge,
  payoutsBadge,
} from "./menuBadges.js";
import { seedRoleGrants } from "./seedRoles.js";

type Answer = number | Error | Record<string, unknown>[];

// A stub database: each SQL answers a count, a failure, or rows.
function stub(answers: Map<string, Answer>) {
  const asked: { sql: string; params: unknown[] }[] = [];
  const client = {
    query: async (sql: string, params: unknown[] = []) => {
      asked.push({ sql, params });
      const answer = answers.get(sql);
      if (answer instanceof Error) throw answer;
      if (Array.isArray(answer)) return { rows: answer };
      return { rows: [{ n: answer ?? 0 }] };
    },
  };
  return { asked, adminforth: { resource: () => ({ dataConnector: { client } }) } };
}

const viewer = (permissions: string[]) => ({ permissions });
const quiet = async <T>(run: () => Promise<T>) => {
  const real = console.error;
  const logged: string[] = [];
  console.error = (line: string) => { logged.push(line); };
  try { return { value: await run(), logged }; } finally { console.error = real; }
};

async function seeded() {
  const { CONSOLE_CATALOG_INPUT } = await import("./index.js");
  return new Map(seedRoleGrants(CONSOLE_CATALOG_INPUT).map((role) => [role.name, role.permissions]));
}

test("a viewer without a kind's door gets no Cases badge and no query: the seeded observer and merchant", async () => {
  const roles = await seeded();
  for (const permissions of [roles.get("observer")!, roles.get("merchant")!, []]) {
    const db = stub(new Map([[OPEN_INCIDENTS_COUNT_SQL, 4]]));
    assert.equal(await casesBadge()(viewer(permissions), db.adminforth), "");
    assert.deepEqual(db.asked, []);
  }
});

test("the Cases badge counts only the kinds the viewer can act on", async () => {
  const roles = await seeded();
  const counts = new Map<string, Answer>([[NONCE_CASES_SQL, 2], [OPEN_INCIDENTS_COUNT_SQL, 3], [OPEN_DEPOSIT_GAPS_SQL, 5]]);
  // The seeded operator acknowledges incidents and holds no other case door.
  const operator = stub(counts);
  assert.equal(await casesBadge()(viewer(roles.get("operator")!), operator.adminforth), "3");
  assert.deepEqual(operator.asked.map((entry) => entry.sql), [OPEN_INCIDENTS_COUNT_SQL]);
  const admin = stub(counts);
  assert.equal(await casesBadge()(viewer(["*"]), admin.adminforth), "10");
  const zero = stub(new Map([[OPEN_INCIDENTS_COUNT_SQL, 0]]));
  assert.equal(await casesBadge()(viewer(["custom:treasury_incidents.acknowledge"]), zero.adminforth), "");
  // Undecided arrivals count for whoever may decide them, and only for them.
  const decider = stub(new Map([[OPEN_ARRIVALS_SQL, 4]]));
  assert.equal(await casesBadge()(viewer(["custom:unrequested_arrivals.decide"]), decider.adminforth), "4");
  assert.deepEqual(decider.asked.map((entry) => entry.sql), [OPEN_ARRIVALS_SQL]);
  const reader = stub(new Map([[OPEN_ARRIVALS_SQL, 4]]));
  assert.equal(await casesBadge()(viewer(["chain_transactions:list"]), reader.adminforth), "");
  assert.deepEqual(reader.asked, []);
});

test("a kind whose read fails drops out alone and is logged", async () => {
  const db = stub(new Map<string, Answer>([[NONCE_CASES_SQL, new Error("permission denied for table x")], [OPEN_INCIDENTS_COUNT_SQL, 3], [OPEN_DEPOSIT_GAPS_SQL, 1]]));
  const { value, logged } = await quiet(() => casesBadge()(viewer(["*"]), db.adminforth));
  assert.equal(value, "4");
  assert.equal(logged.length, 1);
  assert.match(logged[0], /payout_nonce badge failed/);
  const down = stub(new Map<string, Answer>([[OPEN_INCIDENTS_COUNT_SQL, new Error("down")]]));
  assert.equal((await quiet(() => casesBadge()(viewer(["custom:treasury_incidents.acknowledge"]), down.adminforth))).value, "");
});

test("each counted kind's query reads its own table and its waiting statuses", () => {
  for (const kind of CASE_KINDS) {
    const sql = CASE_BADGE_SQL[kind.id];
    if (kind.door === null) {
      assert.equal(sql, undefined, `${kind.id} is runbook-only and must not be counted`);
      continue;
    }
    assert.ok(sql, `${kind.id} has a door but no count`);
    assert.match(sql, new RegExp(`public\\.${kind.table}\\b`), kind.id);
    for (const status of kind.waiting) assert.match(sql, new RegExp(`status IN \\('${status}'\\)`), `${kind.id}: ${status}`);
  }
  assert.match(OPEN_INCIDENTS_COUNT_SQL, /acknowledged_at IS NULL/);
  assert.match(OPEN_DEPOSIT_GAPS_SQL, /kind = 'deposit_gap'/, "a ledger_above_chain gap has no door");
  // A row of the Arrivals tab is a payment's arrivals of one asset: two payments at one address are two decisions.
  assert.match(OPEN_ARRIVALS_SQL, /count\(DISTINCT \(share\.chain_transaction_id, incident\.chain_asset_id\)\)/);
  for (const code of ["reason_code = 'nonce_consumed_elsewhere'", "attention_reason_code = 'nonce_consumed_elsewhere'",
    "last_safe_error_code = 'reconciliation_nonce_advanced'"]) {
    assert.ok(NONCE_CASES_SQL.includes(code), code);
  }
});

test("the Payouts badge: no key, no query; failed in a day plus every queued payout the treasury cannot fund", async () => {
  const none = stub(new Map());
  assert.equal(await payoutsBadge()(viewer(["custom:balances.read"]), none.adminforth), "");
  assert.deepEqual(none.asked, []);

  // Without balances.read only the failed count is read: what a payout can take is a balance.
  const failed = stub(new Map([[FAILED_PAYOUTS_SQL, 2]]));
  assert.equal(await payoutsBadge()(viewer(["withdrawals:list"]), failed.adminforth), "2");
  assert.deepEqual(failed.asked.map((entry) => entry.sql), [FAILED_PAYOUTS_SQL]);

  const asset = "aaaaaaaa-0000-4000-8000-000000000001";
  const short = stub(new Map<string, Answer>([
    [FAILED_PAYOUTS_SQL, 1],
    [QUEUED_SQL, [{ blockchain_id: "n", chain_asset_id: asset, queued_count: 2, queued: "0.0085" }]],
  ]));
  const realFetch = globalThis.fetch;
  const realKey = process.env.FIATLESS_API_KEY;
  process.env.FIATLESS_API_KEY = "console-service-key";
  globalThis.fetch = (async () => Response.json({ networks: [{ network_id: "n", name: "Bitcoin", namespace: "bip122",
    assets: [{ asset_id: asset, symbol: "BTC", payable: "0.0081" }] }] })) as never;
  try {
    assert.equal(await payoutsBadge()(viewer(["withdrawals:list", "custom:balances.read"]), short.adminforth), "3");
  } finally {
    globalThis.fetch = realFetch;
    if (realKey === undefined) delete process.env.FIATLESS_API_KEY;
    else process.env.FIATLESS_API_KEY = realKey;
  }
  const zero = stub(new Map<string, Answer>([[FAILED_PAYOUTS_SQL, 0], [QUEUED_SQL, []]]));
  assert.equal(await payoutsBadge()(viewer(["withdrawals:list", "custom:balances.read"]), zero.adminforth), "");
  const broken = stub(new Map<string, Answer>([[FAILED_PAYOUTS_SQL, new Error("down")], [QUEUED_SQL, new Error("down")]]));
  const { value, logged } = await quiet(() => payoutsBadge()(viewer(["*"]), broken.adminforth));
  assert.equal(value, "");
  assert.equal(logged.length, 2);
  // Failed in the day by its failure time; the schema test (console_shell_reads_test.go) proves a later write does not count.
  assert.match(FAILED_PAYOUTS_SQL, /status = 'failed' AND completed_at > now\(\) - interval '24 hours'/);
});

test("the Networks badge counts this mode's live scanners that are halted, failing or stale", async () => {
  const none = stub(new Map());
  assert.equal(await networksBadge("testnet")(viewer(["withdrawals:list"]), none.adminforth), "");
  assert.deepEqual(none.asked, []);
  const testnet = stub(new Map([[NETWORKS_BEHIND_SQL, 2]]));
  assert.equal(await networksBadge("testnet")(viewer(["blockchains:list"]), testnet.adminforth), "2");
  assert.deepEqual(testnet.asked[0].params, [false]);
  const mainnet = stub(new Map([[NETWORKS_BEHIND_SQL, 0]]));
  assert.equal(await networksBadge("mainnet")(viewer(["blockchains:list"]), mainnet.adminforth), "");
  assert.deepEqual(mainnet.asked[0].params, [true]);
  for (const part of ["halted_at IS NOT NULL", "scanner_stale IS NOT FALSE", "last_error IS NOT NULL", "(chain.network = 'MAINNET') = $1::boolean"]) {
    assert.ok(NETWORKS_BEHIND_SQL.includes(part), part);
  }
});

test("the menu carries the three badges, each with a static tooltip", async () => {
  const { admin } = await import("./index.js");
  const menu = admin.config.menu as { label?: string; badge?: unknown; badgeTooltip?: unknown }[];
  const badged = menu.filter((item) => item.badge !== undefined).map((item) => [item.label, typeof item.badge, item.badgeTooltip]);
  assert.deepEqual(badged, [
    ["Payouts", "function", BADGE_TOOLTIPS.payouts],
    ["Networks", "function", BADGE_TOOLTIPS.networks],
    ["Cases", "function", BADGE_TOOLTIPS.cases],
  ]);
});

// A view a badge counts stands for the table that holds its rows; a lookup the count only joins moves nothing.
const BADGE_VIEW_TABLES: Record<string, string> = { deposit_gaps: "deposit_gap_incidents" };
// A network's mode never changes, and a new network brings its checkpoint, which moves sync.
const BADGE_LOOKUPS = new Set(["blockchains"]);

test("every table a badge counts tells the header, so the badge never waits for a reload", async () => {
  const badges = await import("./menuBadges.js");
  const statements = Object.entries(badges).filter(([name, value]) => name.endsWith("_SQL") && typeof value === "string")
    .map(([name, sql]) => [name, sql as string]);
  // The Payouts badge's queue (readShortfalls); its payable moves with balances in the backend.
  statements.push(["QUEUED_SQL", QUEUED_SQL]);
  assert.ok(statements.length >= 7, String(statements.length));
  const header = readFileSync(new URL("./custom/ConsoleHeader.vue", import.meta.url), "utf8");
  assert.match(header, /<LiveUpdates :topics="BADGE_TOPICS" @change="badgesChanged" \/>/);
  for (const [name, sql] of statements) {
    const tables = [...sql.matchAll(/\bpublic\.([a-z_][a-z0-9_]*)/g)].map((match) => match[1]);
    assert.ok(tables.length > 0, name);
    for (const table of tables) {
      if (BADGE_LOOKUPS.has(table)) continue;
      const topics = TABLE_TOPICS[BADGE_VIEW_TABLES[table] ?? table] ?? [];
      assert.ok(topics.some((topic) => BADGE_TOPICS.includes(topic)), `${name} reads ${table}, which moves ${JSON.stringify(topics)}`);
    }
  }
});

test("a person's own case decision refreshes the badges at once", () => {
  for (const file of ["CaseDialog.vue", "TreasuryCount.vue", "FailPayout.vue"]) {
    const source = readFileSync(new URL(`./custom/${file}`, import.meta.url), "utf8");
    assert.match(source, /void adminforth\.menu\.refreshMenuBadges\(\);\n\s*emit\("(done|counted|failed)"\);/, file);
  }
  // The Cases page's doors are CaseDialog's.
  for (const file of ["AcknowledgeIncident.vue", "CreditDepositGap.vue", "FailConsumedPayout.vue", "PaymentArrivals.vue"]) {
    assert.match(readFileSync(new URL(`./custom/${file}`, import.meta.url), "utf8"), /<CaseDialog\b/, file);
  }
});
